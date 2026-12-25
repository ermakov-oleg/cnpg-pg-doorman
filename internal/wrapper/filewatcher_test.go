package wrapper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

const (
	fwOldConfig = "general:\n  worker_threads: 2\npools:\n  db:\n    server_host: h\n    users:\n      - username: u\n        password: p\n"
	fwNewConfig = "general:\n  worker_threads: 2\npools:\n  db:\n    server_host: h\n    pool_mode: session\n    users:\n      - username: u\n        password: p\n"
	fwThreads8  = "general:\n  worker_threads: 8\npools:\n  db:\n    server_host: h\n    users:\n      - username: u\n        password: p\n"
)

type fwReloader struct {
	reloads  int
	restarts int
	starts   int
	// err makes the signals fail, as for a process that is not running.
	err error
}

func (f *fwReloader) Reload() error {
	if f.err != nil {
		return f.err
	}
	f.reloads++
	return nil
}

func (f *fwReloader) Restart() error {
	if f.err != nil {
		return f.err
	}
	f.restarts++
	return nil
}

func (f *fwReloader) Starts() int { return f.starts }

func newTestFileWatcher(t *testing.T, tester ConfigTester) (*FileWatcher, *fwReloader, string, string) {
	t.Helper()
	dir := t.TempDir()
	source := filepath.Join(dir, "mounted.yaml")
	runtimePath := filepath.Join(dir, "pg_doorman.yaml")
	if err := os.WriteFile(source, []byte(fwOldConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	reloader := &fwReloader{}
	fw := NewFileWatcher(source, runtimePath, nil, reloader, testLogger())
	fw.testConfig = tester
	return fw, reloader, source, runtimePath
}

func TestFileWatcherApplyInitialAndReload(t *testing.T) {
	tester := func(_ context.Context, _ string) error { return nil }
	fw, reloader, source, runtimePath := newTestFileWatcher(t, tester)

	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(runtimePath); string(data) != fwOldConfig {
		t.Fatalf("runtime config not materialized: %q", data)
	}

	// No change: no reload.
	fw.check(context.Background())
	if reloader.reloads+reloader.restarts != 0 {
		t.Fatalf("no-op check must not signal the process")
	}

	// Reloadable change: SIGHUP path.
	if err := os.WriteFile(source, []byte(fwNewConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	fw.check(context.Background())
	if reloader.reloads != 1 || reloader.restarts != 0 {
		t.Errorf("reloads=%d restarts=%d, want 1/0", reloader.reloads, reloader.restarts)
	}
	if data, _ := os.ReadFile(runtimePath); string(data) != fwNewConfig {
		t.Errorf("runtime config not updated")
	}
}

func TestFileWatcherRestartsOnNonReloadableChange(t *testing.T) {
	tester := func(_ context.Context, _ string) error { return nil }
	fw, reloader, source, _ := newTestFileWatcher(t, tester)
	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(source, []byte(fwThreads8), 0o600); err != nil {
		t.Fatal(err)
	}
	fw.check(context.Background())
	if reloader.restarts != 1 || reloader.reloads != 0 {
		t.Errorf("worker_threads change must restart, got reloads=%d restarts=%d", reloader.reloads, reloader.restarts)
	}
}

func TestFileWatcherKeepsOldConfigWhenBinaryRejects(t *testing.T) {
	calls := 0
	tester := func(_ context.Context, _ string) error {
		calls++
		if calls > 1 {
			return errors.New("rejected")
		}
		return nil
	}
	fw, reloader, source, runtimePath := newTestFileWatcher(t, tester)
	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(source, []byte(fwNewConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	fw.check(context.Background())
	if reloader.reloads+reloader.restarts != 0 {
		t.Error("rejected config must not signal the process")
	}
	if data, _ := os.ReadFile(runtimePath); string(data) != fwOldConfig {
		t.Errorf("runtime config must keep the last-good content, got %q", data)
	}

	// Change is retried on the next poll (lastApplied not advanced).
	fw.check(context.Background())
	if calls < 3 {
		t.Errorf("rejected change must be retried, tester calls = %d", calls)
	}
}

func writeSource(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertConverged(t *testing.T, runtimePath, want string) {
	t.Helper()
	if data, _ := os.ReadFile(runtimePath); string(data) != want {
		t.Errorf("runtime config = %q, want %q", data, want)
	}
	if got := testutil.ToFloat64(ConfigStale); got != 0 {
		t.Errorf("config_stale = %v, want 0", got)
	}
}

// A -> B -> A where B never reached the process.
func TestFileWatcherRollsBackAfterFailedSignal(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		// startedOnB: the process came back and read B before the rollback.
		startedOnB            bool
		wantReload, wantStart int
	}{
		"failed reload":                 {fwNewConfig, false, 1, 0},
		"failed restart":                {fwThreads8, false, 0, 1},
		"process started on B":          {fwNewConfig, true, 1, 0},
		"process started on B, restart": {fwThreads8, true, 0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			fw, reloader, source, runtimePath := newTestFileWatcher(t, nil)
			if err := fw.ApplyInitial(context.Background()); err != nil {
				t.Fatal(err)
			}

			reloader.err = errors.New("process not running")
			writeSource(t, source, tc.change)
			fw.check(context.Background())
			if got := testutil.ToFloat64(ConfigStale); got != 1 {
				t.Errorf("config_stale = %v, want 1 after a failed signal", got)
			}
			if tc.startedOnB {
				reloader.starts++
			}

			reloader.err = nil
			writeSource(t, source, fwOldConfig)
			fw.check(context.Background())
			assertConverged(t, runtimePath, fwOldConfig)
			if reloader.reloads != tc.wantReload || reloader.restarts != tc.wantStart {
				t.Errorf("reloads=%d restarts=%d, want %d/%d",
					reloader.reloads, reloader.restarts, tc.wantReload, tc.wantStart)
			}

			fw.check(context.Background())
			if reloader.reloads+reloader.restarts != 1 {
				t.Error("a converged state must not signal the process again")
			}
		})
	}
}

func TestFileWatcherRollbackAfterRejectedConfigClearsStale(t *testing.T) {
	reject := false
	fw, reloader, source, runtimePath := newTestFileWatcher(t, func(context.Context, string) error {
		if reject {
			return errors.New("rejected")
		}
		return nil
	})
	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}

	reject = true
	writeSource(t, source, fwNewConfig)
	fw.check(context.Background())
	writeSource(t, source, fwOldConfig)
	fw.check(context.Background())

	assertConverged(t, runtimePath, fwOldConfig)
	if reloader.reloads+reloader.restarts != 0 {
		t.Error("the process never left the old config and must not be signaled")
	}
}

// The process was down when the config changed and then started on the new one.
func TestFileWatcherDoesNotSignalProcessStartedOnNewConfig(t *testing.T) {
	fw, reloader, source, runtimePath := newTestFileWatcher(t, nil)
	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}

	reloader.err = errors.New("process not running")
	writeSource(t, source, fwThreads8)
	fw.check(context.Background())
	reloader.err = nil
	reloader.starts++
	fw.check(context.Background())

	assertConverged(t, runtimePath, fwThreads8)
	if reloader.reloads+reloader.restarts != 0 {
		t.Errorf("reloads=%d restarts=%d, want none", reloader.reloads, reloader.restarts)
	}
}

func TestFileWatcherRotatesCertificateWithoutConfigChange(t *testing.T) {
	dir := t.TempDir()
	paths := &TLSPaths{
		SourceCert: filepath.Join(dir, "src.crt"), SourceKey: filepath.Join(dir, "src.key"),
		RuntimeCert: filepath.Join(dir, "run.crt"), RuntimeKey: filepath.Join(dir, "run.key"),
	}
	writePair := func(cert, key []byte) {
		t.Helper()
		writeSource(t, paths.SourceCert, string(cert))
		writeSource(t, paths.SourceKey, string(key))
	}
	assertRuntimePair := func(want []byte) {
		t.Helper()
		cert, _ := os.ReadFile(paths.RuntimeCert)
		key, _ := os.ReadFile(paths.RuntimeKey)
		if string(cert) != string(want) {
			t.Fatal("unexpected runtime certificate")
		}
		assertPKCS8Pair(t, cert, key)
	}

	fw, reloader, _, _ := newTestFileWatcher(t, nil)
	fw.tls = paths
	cert1, key1 := newKeyPair(t)
	writePair(cert1, key1)
	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRuntimePair(cert1)

	// A half-rotated pair keeps the working one.
	cert2, key2 := newKeyPair(t)
	writePair(cert2, key1)
	fw.check(context.Background())
	assertRuntimePair(cert1)
	if reloader.reloads+reloader.restarts != 0 {
		t.Fatal("a mismatched pair must not signal the process")
	}

	writePair(cert2, key2)
	fw.check(context.Background())
	assertRuntimePair(cert2)
	if reloader.restarts != 1 || reloader.reloads != 0 {
		t.Errorf("reloads=%d restarts=%d, want one restart", reloader.reloads, reloader.restarts)
	}
}

// The candidate config must be tested against the candidate pair: the runtime
// one is still the old pair, or does not exist at the first start.
func TestFileWatcherTestsConfigWithCandidatePair(t *testing.T) {
	dir := t.TempDir()
	paths := &TLSPaths{
		SourceCert: filepath.Join(dir, "src.crt"), SourceKey: filepath.Join(dir, "src.key"),
		RuntimeCert: filepath.Join(dir, "run.crt"), RuntimeKey: filepath.Join(dir, "run.key"),
	}
	cert, key := newKeyPair(t)
	writeSource(t, paths.SourceCert, string(cert))
	writeSource(t, paths.SourceKey, string(key))

	tested := false
	fw, _, source, runtimePath := newTestFileWatcher(t, func(_ context.Context, path string) error {
		tested = true
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		cfg, err := ValidateConfigBytes(data)
		if err != nil {
			return err
		}
		candidateCert, certErr := os.ReadFile(cfg.General.TLSCertificate)
		candidateKey, keyErr := os.ReadFile(cfg.General.TLSPrivateKey)
		if err := errors.Join(certErr, keyErr); err != nil {
			return err
		}
		assertPKCS8Pair(t, candidateCert, candidateKey)
		return nil
	})
	fw.tls = paths
	config := "general:\n  tls_certificate: " + paths.RuntimeCert + "\n  tls_private_key: " + paths.RuntimeKey +
		"\npools:\n  db:\n    server_host: h\n    users:\n      - username: u\n        password: p\n"
	writeSource(t, source, config)

	if err := fw.ApplyInitial(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !tested {
		t.Fatal("the config was not tested")
	}
	if data, _ := os.ReadFile(runtimePath); string(data) != config {
		t.Errorf("runtime config = %q, want the original paths", data)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.next")); len(leftovers) != 0 {
		t.Errorf("candidate files left behind: %v", leftovers)
	}
}
