package wrapper

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestPoolerStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pg_doorman.yaml")
	expect := func(code int, body string, up float64) {
		t.Helper()
		rec := httptest.NewRecorder()
		PoolerStatusHandler(path).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PoolerStatusPath, nil))
		if rec.Code != code || strings.TrimSpace(rec.Body.String()) != body {
			t.Errorf("status = %d %q, want %d %q", rec.Code, rec.Body.String(), code, body)
		}
		if got := testutil.ToFloat64(NewPoolerUpGauge(path)); got != up {
			t.Errorf("gauge = %v, want %v", got, up)
		}
	}

	expect(http.StatusServiceUnavailable, errNoConfig.Error(), 0)

	listener, err := net.Listen("tcp4", "127.0.0.1:0") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("general:\n  port: %d\npools:\n  app: {server_host: localhost, server_port: 5432, auth_query: {query: q, user: u, database: d}}\n",
		listener.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	expect(http.StatusOK, "ok", 1)

	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	expect(http.StatusServiceUnavailable, errNotListening.Error(), 0)
}
