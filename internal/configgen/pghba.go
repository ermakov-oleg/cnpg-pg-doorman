package configgen

import (
	"fmt"
	"net/netip"
	"strings"
)

// renderPgHBA validates the access rules and appends explicit reject rules:
// pg_doorman does not document what happens when no rule matches.
func renderPgHBA(rules []string) (string, error) {
	if len(rules) == 0 {
		return "", nil
	}
	lines := make([]string, 0, len(rules)+2)
	for i, rule := range rules {
		expanded, err := normalizeHBARule(rule)
		if err != nil {
			return "", fmt.Errorf("general.pgHBA[%d] %q: %w", i, rule, err)
		}
		lines = append(lines, expanded...)
	}
	lines = append(lines, "host all all 0.0.0.0/0 reject", "host all all ::/0 reject")
	return strings.Join(lines, "\n") + "\n", nil
}

// normalizeHBARule accepts the subset of pg_hba.conf that pg_doorman supports.
// Anything else would be a rule that silently does not do what it says. A list of
// names becomes one rule per name: pg_doorman takes "a,b" for a single name.
func normalizeHBARule(rule string) ([]string, error) {
	if strings.ContainsAny(rule, "\r\n#\"") {
		return nil, fmt.Errorf("line breaks, comments and quotes are not supported")
	}
	fields := strings.Fields(rule)
	if len(fields) != 5 {
		return nil, fmt.Errorf("expected \"type database user address method\"")
	}
	switch fields[0] {
	case "host", "hostssl", "hostnossl":
	default:
		return nil, fmt.Errorf("type must be host, hostssl or hostnossl")
	}
	for _, names := range fields[1:3] {
		for _, name := range strings.Split(names, ",") {
			switch {
			case name == "":
				return nil, fmt.Errorf("empty name in %q", names)
			case strings.ContainsAny(name[:1], "+/@"),
				name == "sameuser", name == "samerole", name == "samegroup", name == "replication":
				return nil, fmt.Errorf("%q is not supported, use names or \"all\"", name)
			}
		}
	}
	prefix, err := netip.ParsePrefix(fields[3])
	if err != nil {
		return nil, fmt.Errorf("address must be in CIDR notation")
	}
	if prefix != prefix.Masked() {
		return nil, fmt.Errorf("address has bits set to the right of the mask, use %s", prefix.Masked())
	}
	switch fields[4] {
	case "scram-sha-256", "md5", "reject":
	case "trust":
		return nil, fmt.Errorf("trust would admit clients without a password")
	default:
		return nil, fmt.Errorf("method must be scram-sha-256, md5 or reject")
	}
	// md5 admits SCRAM passwords in PostgreSQL. pg_doorman would skip the rule
	// for them and go on to the next one, usually a reject.
	methods := []string{fields[4]}
	if fields[4] == "md5" {
		methods = []string{"scram-sha-256", "md5"}
	}
	var lines []string
	for _, database := range strings.Split(fields[1], ",") {
		for _, user := range strings.Split(fields[2], ",") {
			for _, method := range methods {
				lines = append(lines, strings.Join([]string{fields[0], database, user, fields[3], method}, " "))
			}
		}
	}
	return lines, nil
}
