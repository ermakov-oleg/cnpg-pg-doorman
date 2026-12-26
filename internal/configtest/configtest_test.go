package configtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

// fakeDoorman logs every run and rejects configs that contain "bad". It also
// fails when the certificate files from the config do not exist.
const fakeDoorman = `#!/bin/sh
echo run >> "$(dirname "$0")/runs"
for f in $(sed -n 's/^ *tls_[a-z_]*: *//p' "$1"); do
  [ -r "$f" ] || { echo "no file $f"; exit 1; }
done
if grep -q bad "$1"; then echo "invalid value"; exit 78; fi
`

func newTester(t *testing.T) (*Tester, func() int) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	binary := filepath.Join(t.TempDir(), "pg_doorman")
	if err := os.WriteFile(binary, []byte(fakeDoorman), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	tester, err := New(binary)
	if err != nil {
		t.Fatal(err)
	}
	return tester, func() int {
		data, _ := os.ReadFile(filepath.Join(filepath.Dir(binary), "runs"))
		return strings.Count(string(data), "run")
	}
}

func config(value string) []byte {
	return []byte("general:\n  tls_certificate: " + wrapper.RuntimeTLSCertPath +
		"\n  tls_private_key: " + wrapper.ConvertedTLSKeyPath + "\n  value: " + value + "\n")
}

func TestAcceptedConfigIsTestedOnce(t *testing.T) {
	tester, runs := newTester(t)
	for range 2 {
		if err := tester.Test(context.Background(), config("good")); err != nil {
			t.Fatal(err)
		}
	}
	if got := runs(); got != 1 {
		t.Errorf("runs = %d, want 1", got)
	}
}

func TestRejectedConfig(t *testing.T) {
	tester, runs := newTester(t)
	for range 2 {
		err := tester.Test(context.Background(), config("bad"))
		if !errors.Is(err, wrapper.ErrConfigRejected) {
			t.Fatalf("err = %v, want ErrConfigRejected", err)
		}
		if !strings.Contains(err.Error(), "invalid value") {
			t.Errorf("err = %v, want the reason from pg_doorman", err)
		}
	}
	if got := runs(); got != 2 {
		t.Errorf("runs = %d, want 2: a rejected config must not be cached", got)
	}
	left, err := filepath.Glob(filepath.Join(tester.dir, "*.yaml"))
	if err != nil || len(left) != 0 {
		t.Errorf("config files left behind: %v %v", left, err)
	}
}

func TestMissingBinaryIsNotARejection(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	tester, err := New(filepath.Join(t.TempDir(), "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tester.Test(context.Background(), config("good")); err == nil || errors.Is(err, wrapper.ErrConfigRejected) {
		t.Errorf("err = %v, want an error that is not ErrConfigRejected", err)
	}
}
