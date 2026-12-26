package wrapper

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRestarter struct {
	restarts int
}

func (f *fakeRestarter) Restart() error {
	f.restarts++
	return nil
}

func TestRoleWatcherRestartsOnDemotion(t *testing.T) {
	// After a failover the demoted primary keeps serving long-lived client
	// connections through its pooler; only a session drop makes clients
	// reconnect through the Service to the new primary.
	roleFile := filepath.Join(t.TempDir(), "role")
	if err := os.WriteFile(roleFile, []byte("primary"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarter := &fakeRestarter{}
	w := NewRoleWatcher(roleFile, restarter, testLogger())

	w.check(context.Background())
	if restarter.restarts != 0 {
		t.Fatalf("no restart expected while primary, got %d", restarter.restarts)
	}

	if err := os.WriteFile(roleFile, []byte("replica"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.check(context.Background())
	if restarter.restarts != 1 {
		t.Errorf("demotion primary->replica must restart the pooler, got %d restarts", restarter.restarts)
	}

	// No repeated restarts while the role stays replica.
	w.check(context.Background())
	if restarter.restarts != 1 {
		t.Errorf("no repeated restarts expected, got %d", restarter.restarts)
	}
}

func TestRoleWatcherIgnoresPromotionAndEmpty(t *testing.T) {
	roleFile := filepath.Join(t.TempDir(), "role")
	if err := os.WriteFile(roleFile, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	restarter := &fakeRestarter{}
	w := NewRoleWatcher(roleFile, restarter, testLogger())

	// Empty label (pod starting) then promotion replica->primary: no restarts.
	w.check(context.Background())
	if err := os.WriteFile(roleFile, []byte("replica"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.check(context.Background())
	if err := os.WriteFile(roleFile, []byte("primary"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.check(context.Background())

	if restarter.restarts != 0 {
		t.Errorf("promotion/empty transitions must not restart, got %d", restarter.restarts)
	}
}

func TestRoleWatcherMissingFile(t *testing.T) {
	restarter := &fakeRestarter{}
	w := NewRoleWatcher(filepath.Join(t.TempDir(), "absent"), restarter, testLogger())
	w.check(context.Background())
	if restarter.restarts != 0 {
		t.Errorf("missing role file must be a no-op, got %d restarts", restarter.restarts)
	}
}

type countingRestarter struct{ restarts atomic.Int32 }

func (c *countingRestarter) Restart() error {
	c.restarts.Add(1)
	return nil
}

// The instance is demoted within the first poll interval.
func TestRoleWatcherSeesDemotionBeforeFirstTick(t *testing.T) {
	roleFile := filepath.Join(t.TempDir(), "role")
	if err := os.WriteFile(roleFile, []byte("primary"), 0o600); err != nil {
		t.Fatal(err)
	}
	restarter := &countingRestarter{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewRoleWatcher(roleFile, restarter, testLogger()).Run(ctx, 1)
	}()
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(roleFile, []byte("replica"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for restarter.restarts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if got := restarter.restarts.Load(); got != 1 {
		t.Errorf("a demotion before the first tick must restart the pooler once, got %d", got)
	}
}

// The kubelet updates the downward-API file up to a minute late: the restart
// follows the file, and a stale role in between changes nothing.
func TestRoleWatcherDelayedRoleFile(t *testing.T) {
	roleFile := filepath.Join(t.TempDir(), "role")
	restarter := &fakeRestarter{}
	w := NewRoleWatcher(roleFile, restarter, testLogger())
	for _, step := range []struct {
		role string
		want int
	}{
		{"primary", 0}, {"primary", 0}, {"", 0}, {"primary", 0}, {"", 0}, {"replica", 1}, {"replica", 1}, {"primary", 1}, {"replica", 2},
	} {
		if err := os.WriteFile(roleFile, []byte(step.role), 0o600); err != nil {
			t.Fatal(err)
		}
		w.check(context.Background())
		if restarter.restarts != step.want {
			t.Fatalf("role %q: %d restarts, want %d", step.role, restarter.restarts, step.want)
		}
	}
}
