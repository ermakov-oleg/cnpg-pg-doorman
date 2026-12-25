package configgen

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

func TestRenderPgHBA(t *testing.T) {
	got, err := renderPgHBA([]string{
		"hostssl  app  app,reports   10.0.0.0/8  scram-sha-256",
		"host all batch 10.1.0.0/16 md5",
		"host all all fd00::/8 reject",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "hostssl app app 10.0.0.0/8 scram-sha-256\n" +
		"hostssl app reports 10.0.0.0/8 scram-sha-256\n" +
		"host all batch 10.1.0.0/16 scram-sha-256\n" +
		"host all batch 10.1.0.0/16 md5\n" +
		"host all all fd00::/8 reject\n" +
		"host all all 0.0.0.0/0 reject\n" +
		"host all all ::/0 reject\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got, err := renderPgHBA(nil); got != "" || err != nil {
		t.Errorf("no rules must render nothing, got %q, %v", got, err)
	}
}

func TestRenderPgHBA_Invalid(t *testing.T) {
	for _, rule := range []string{
		"",
		"local all all scram-sha-256",
		"host all all scram-sha-256",
		"host all all 10.0.0.1 scram-sha-256",
		"host all all 10.0.0.1/8 scram-sha-256",
		"host all all 10.0.0.0 255.0.0.0 scram-sha-256",
		"host all all 10.0.0.0/8 trust",
		"host all all 10.0.0.0/8 cert",
		"host all /^app--[0-9]+$ 10.0.0.0/8 md5",
		"host all +admins 10.0.0.0/8 md5",
		"host sameuser all 10.0.0.0/8 md5",
		"host all app, 10.0.0.0/8 md5",
		"host all \"app\" 10.0.0.0/8 md5",
		"host all all 10.0.0.0/8 md5\nhost all all 0.0.0.0/0 trust",
	} {
		if _, err := renderPgHBA([]string{rule}); err == nil {
			t.Errorf("rule %q must be rejected", rule)
		}
	}
}

func TestGenerate_ClientAccess(t *testing.T) {
	render := func(general *v1alpha1.GeneralSpec) wrapper.GeneralConfig {
		t.Helper()
		spec := minimalSpec()
		spec.General = general
		data, err := Generate(spec, 6432, 9127, nil, &TLSFiles{Certificate: "/c", PrivateKey: "/k"})
		if err != nil {
			t.Fatal(err)
		}
		var cfg wrapper.DoormanConfig
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg.General
	}

	if got := render(nil); got.TLSMode != "allow" || got.PgHBA != "" {
		t.Errorf("defaults: tls_mode %q, pg_hba %q", got.TLSMode, got.PgHBA)
	}
	got := render(&v1alpha1.GeneralSpec{
		TLSMode: "require",
		PgHBA:   []string{"hostssl all all 10.0.0.0/8 scram-sha-256"},
	})
	if got.TLSMode != "require" || !strings.HasPrefix(got.PgHBA, "hostssl all all 10.0.0.0/8 scram-sha-256\n") {
		t.Errorf("tls_mode %q, pg_hba %q", got.TLSMode, got.PgHBA)
	}

	spec := minimalSpec()
	spec.General = &v1alpha1.GeneralSpec{PgHBA: []string{"host all all 0.0.0.0/0 trust"}}
	if _, err := Generate(spec, 6432, 9127, nil, nil); err == nil {
		t.Error("an invalid rule must fail the rendering")
	}
}
