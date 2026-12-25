package wrapper

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

// PoolerStatusPath answers 200 while the pooler port accepts connections, and
// 503 with a short reason otherwise. It must not be a kubelet probe: a broken
// pooler must not make the PostgreSQL pod NotReady.
const PoolerStatusPath = "/pooler"

// These texts are served without authentication and end up in the PgDoorman
// status, so they carry no details.
var (
	errNoConfig     = errors.New("no valid configuration or certificate yet")
	errNotListening = errors.New("pg_doorman does not accept connections")
)

// procNetFiles list the TCP sockets of the pod.
var procNetFiles = []string{"/proc/net/tcp", "/proc/net/tcp6"}

// tcpListen is the LISTEN state in procNetFiles.
const tcpListen = "0A"

// CheckPooler returns nil while something listens on the port of the runtime
// config. It reads the socket table: a test connection would show up in the
// logs and metrics of pg_doorman.
func CheckPooler(configPath string) error {
	data, err := os.ReadFile(configPath) //nolint:gosec // fixed path
	if err != nil {
		return errNoConfig
	}
	cfg, err := ValidateConfigBytes(data)
	if err != nil {
		return errNoConfig
	}
	for _, file := range procNetFiles {
		if listening(file, cfg.General.Port) {
			return nil
		}
	}
	return errNotListening
}

func listening(file string, port int) bool {
	f, err := os.Open(file) //nolint:gosec // fixed path
	if err != nil {
		// No IPv6 on the node.
		return false
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// sl local_address rem_address st ...
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[3] != tcpListen {
			continue
		}
		_, hexPort, _ := strings.Cut(fields[1], ":")
		if got, err := strconv.ParseUint(hexPort, 16, 16); err == nil && int(got) == port {
			return true
		}
	}
	return false
}

// PoolerStatusHandler serves PoolerStatusPath.
func PoolerStatusHandler(configPath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := CheckPooler(configPath); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, "ok")
	})
}

// NewPoolerUpGauge reports the result of CheckPooler.
func NewPoolerUpGauge(configPath string) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "pg_doorman_wrapper_pooler_up",
		Help: "1 when the pooler port accepts connections.",
	}, func() float64 {
		if CheckPooler(configPath) != nil {
			return 0
		}
		return 1
	})
}
