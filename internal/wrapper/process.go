package wrapper

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"log/slog"
)

const (
	// PgDoormanBinary is the runtime pg_doorman path. It lives on tmpfs (the
	// image copy is seeded/synced by BinarySyncer), so that an in-place upgrade
	// can replace it.
	PgDoormanBinary   = RuntimeBinaryPath
	initialBackoff    = 1 * time.Second
	maxBackoff        = 30 * time.Second
	backoffMultiplier = 2
	// backoffResetUptime: a process that lived this long proves the previous
	// start was viable — reset the penalty instead of accumulating it across
	// rare crashes spread over weeks.
	backoffResetUptime = 60 * time.Second
	// terminationTimeout is how long pg_doorman may take to exit after SIGTERM
	// before it gets SIGKILL. It closes all sessions at once and does not wait
	// for transactions.
	terminationTimeout = 15 * time.Second
)

type Process struct {
	configPath string
	binary     string
	waitDelay  time.Duration
	cmd        *exec.Cmd
	// restartRequested marks that the next exit was asked for by Restart: it is
	// not a crash.
	restartRequested bool
	starts           int
	mu               sync.Mutex
	logger           *slog.Logger
}

func NewProcess(configPath string, logger *slog.Logger) *Process {
	return &Process{
		configPath: configPath,
		binary:     PgDoormanBinary,
		waitDelay:  terminationTimeout,
		logger:     logger,
	}
}

func (p *Process) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	cmd := exec.CommandContext(ctx, p.binary, p.configPath) //nolint:gosec // fixed binary path, config path is our constant
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// The default Cancel sends SIGKILL: pg_doorman gets no chance to close its connections.
	cmd.Cancel = func() error {
		p.logger.Info("sending SIGTERM to pg_doorman", "pid", cmd.Process.Pid)
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = p.waitDelay
	p.cmd = cmd

	if err := p.cmd.Start(); err != nil {
		return fmt.Errorf("failed to start pg_doorman: %w", err)
	}

	p.starts++
	p.logger.Info("pg_doorman started", "pid", p.cmd.Process.Pid)
	return nil
}

// Starts returns how many times the supervisor started pg_doorman.
func (p *Process) Starts() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

// Pid returns the currently supervised pid (0 when not running).
func (p *Process) Pid() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pidLocked()
}

func (p *Process) pidLocked() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

// signalLocked sends sig to the supervised process. Callers hold p.mu.
func (p *Process) signalLocked(sig syscall.Signal) error {
	pid := p.pidLocked()
	if pid == 0 {
		return fmt.Errorf("process not running")
	}
	return syscall.Kill(pid, sig)
}

func (p *Process) Wait() error {
	p.mu.Lock()
	cmd := p.cmd
	p.mu.Unlock()

	if cmd == nil || cmd.Process == nil {
		return fmt.Errorf("process not started")
	}
	return cmd.Wait()
}

// Restart stops pg_doorman, and RunWithRestart starts a new process, which picks
// up the new config, certificate and binary. All client sessions are closed at
// once, also in the middle of a transaction. The exit is planned: no backoff,
// and it is not counted as a crash.
//
// SIGUSR2 is not an alternative: it hands clients over to a new process, but
// the released pg_doorman binaries cannot do that for TLS sessions, and these
// clients would hang.
func (p *Process) Restart() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	pid := p.pidLocked()
	if pid == 0 {
		return fmt.Errorf("process not running")
	}

	p.logger.Info("sending SIGTERM to pg_doorman for a planned restart", "pid", pid)
	if err := p.signalLocked(syscall.SIGTERM); err != nil {
		return err
	}
	p.restartRequested = true
	return nil
}

func (p *Process) consumeRestartRequest() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	requested := p.restartRequested
	p.restartRequested = false
	return requested
}

func (p *Process) Reload() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	pid := p.pidLocked()
	if pid == 0 {
		return fmt.Errorf("process not running")
	}

	p.logger.Info("sending SIGHUP to pg_doorman", "pid", pid)
	return p.signalLocked(syscall.SIGHUP)
}

// backoffAfterExit returns the delay before the next start attempt.
func backoffAfterExit(current, uptime time.Duration) time.Duration {
	if uptime >= backoffResetUptime {
		return initialBackoff
	}
	return min(current*backoffMultiplier, maxBackoff)
}

// RunWithRestart runs pg_doorman and restarts it on crash with exponential backoff.
// The backoff resets after a sufficiently long uptime.
// Stops when the context is canceled.
func (p *Process) RunWithRestart(ctx context.Context) error {
	backoff := initialBackoff

	for {
		startedAt := time.Now()
		if err := p.Start(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.logger.Error("failed to start pg_doorman, retrying", "error", err, "backoff", backoff)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff = min(backoff*backoffMultiplier, maxBackoff)
			continue
		}

		err := p.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if p.consumeRestartRequest() {
			p.logger.Info("pg_doorman stopped for a planned restart", "error", err)
			continue
		}

		uptime := time.Since(startedAt)
		ProcessRestartsTotal.Inc()
		backoff = backoffAfterExit(backoff, uptime)
		p.logger.Error("pg_doorman exited unexpectedly, restarting", "error", err, "backoff", backoff, "uptime", uptime)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
}
