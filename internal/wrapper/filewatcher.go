package wrapper

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"time"
)

// Reloader asks the running pg_doorman process to re-read its config, or to
// restart when the change touches something SIGHUP cannot apply.
type Reloader interface {
	Reload() error
	Restart() error
	// Starts counts process starts: a process started after the files were
	// replaced already runs on them.
	Starts() int
}

// TLSPaths locates the mounted server certificate and the working copies
// pg_doorman reads. The working copies change only as a validated pair.
type TLSPaths struct {
	SourceCert, SourceKey   string
	RuntimeCert, RuntimeKey string
}

const tlsCandidateSuffix = ".next"

// fileState is everything pg_doorman reads from the mounted Secrets.
type fileState struct {
	config, cert, key []byte
}

func (s *fileState) equal(other *fileState) bool {
	return s != nil && other != nil &&
		bytes.Equal(s.config, other.config) && s.tlsEqual(other)
}

func (s *fileState) tlsEqual(other *fileState) bool {
	return bytes.Equal(s.cert, other.cert) && bytes.Equal(s.key, other.key)
}

// FileWatcher polls the rendered config and the server certificate mounted
// from Secrets and applies changes to the running pg_doorman. The wrapper has
// no kube client: the plugin controller renders the config centrally.
type FileWatcher struct {
	sourcePath  string
	runtimePath string
	tls         *TLSPaths
	process     Reloader
	testConfig  ConfigTester
	logger      *slog.Logger

	// materialized is what the runtime files hold (nil when unknown), applied
	// is what the process was last told to run on. They differ after a failed
	// signal, until a retry or a process start brings them together.
	materialized *fileState
	applied      *fileState
	// startsAtWrite is the process start count right after the runtime files
	// were replaced.
	startsAtWrite int
	// needsRestart accumulates over replacements the process was not told
	// about: it may run on any of them.
	needsRestart bool
}

// NewFileWatcher creates a watcher over the mounted files; tls is nil when
// pg_doorman does not terminate TLS.
func NewFileWatcher(
	sourcePath, runtimePath string,
	tls *TLSPaths,
	process Reloader,
	logger *slog.Logger,
) *FileWatcher {
	return &FileWatcher{
		sourcePath:  sourcePath,
		runtimePath: runtimePath,
		tls:         tls,
		process:     process,
		testConfig:  NewBinaryConfigTester(PgDoormanBinary),
		logger:      logger,
	}
}

// ApplyInitial materializes the initial files before pg_doorman starts.
func (w *FileWatcher) ApplyInitial(ctx context.Context) error {
	desired, err := w.readSources()
	if err != nil {
		return err
	}
	if err := w.materialize(ctx, desired); err != nil {
		return err
	}
	w.applied = desired
	return nil
}

// Run polls for changes until the context is done.
func (w *FileWatcher) Run(ctx context.Context, pollIntervalSec int) {
	ticker := time.NewTicker(time.Duration(pollIntervalSec) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.check(ctx)
		}
	}
}

func (w *FileWatcher) check(ctx context.Context) {
	desired, err := w.readSources()
	if err != nil {
		ConfigStale.Set(1)
		w.logger.Warn("failed to read the mounted config or certificate", "error", err)
		return
	}
	if desired.equal(w.applied) && desired.equal(w.materialized) {
		ConfigStale.Set(0)
		return
	}
	ConfigStale.Set(1)

	if !desired.equal(w.materialized) {
		if !bytes.Equal(desired.config, w.applied.config) {
			w.logger.Info("rendered config changed")
		}
		if !desired.tlsEqual(w.applied) {
			w.logger.Info("server certificate changed")
		}
		previous := w.materialized
		if err := w.materialize(ctx, desired); err != nil {
			w.logger.Error("failed to apply the change, keeping the running config", "error", err)
			ReloadsTotal.WithLabelValues("failure").Inc()
			return
		}
		w.needsRestart = w.needsRestart ||
			changeNeedsRestart(w.applied, desired) || changeNeedsRestart(previous, desired)
	}

	restart := w.needsRestart
	if w.process.Starts() == w.startsAtWrite {
		signal := w.process.Reload
		if restart {
			w.logger.Warn("non-reloadable config fields or the certificate changed, restarting pg_doorman")
			signal = w.process.Restart
		}
		if err := signal(); err != nil {
			w.logger.Error("failed to signal pg_doorman", "error", err)
			ReloadsTotal.WithLabelValues("failure").Inc()
			return
		}
	}

	w.applied = desired
	w.needsRestart = false
	ConfigStale.Set(0)
	ReloadsTotal.WithLabelValues("success").Inc()
	w.logger.Info("config reloaded successfully", "restarted", restart)
}

// changeNeedsRestart reports whether SIGHUP is not enough: pg_doorman loads
// the certificate and some config fields only at process start.
func changeNeedsRestart(from, to *fileState) bool {
	if from == nil {
		return true
	}
	if !from.tlsEqual(to) {
		return true
	}
	oldCfg, oldErr := ValidateConfigBytes(from.config)
	newCfg, newErr := ValidateConfigBytes(to.config)
	return oldErr != nil || newErr != nil || NeedsProcessRestart(oldCfg, newCfg)
}

func (w *FileWatcher) readSources() (*fileState, error) {
	state := &fileState{}
	var err error
	if state.config, err = os.ReadFile(w.sourcePath); err != nil {
		return nil, err
	}
	if w.tls == nil {
		return state, nil
	}
	if state.cert, err = os.ReadFile(w.tls.SourceCert); err != nil {
		return nil, err
	}
	if state.key, err = os.ReadFile(w.tls.SourceKey); err != nil {
		return nil, err
	}
	return state, nil
}

// materialize validates the candidate with the real binary (SIGHUP delivery
// does not mean acceptance, and a rejected file on disk would crash-loop any
// later restart) and then replaces the runtime files.
func (w *FileWatcher) materialize(ctx context.Context, state *fileState) error {
	if _, err := ValidateConfigBytes(state.config); err != nil {
		return err
	}

	testData := state.config
	var key []byte
	if w.tls != nil {
		var err error
		if key, err = convertKeyPair(state.cert, state.key); err != nil {
			return err
		}
		candidateCert := w.tls.RuntimeCert + tlsCandidateSuffix
		candidateKey := w.tls.RuntimeKey + tlsCandidateSuffix
		defer func() {
			_ = os.Remove(candidateCert)
			_ = os.Remove(candidateKey)
		}()
		if err := AtomicWrite(candidateCert, state.cert); err != nil {
			return err
		}
		if err := AtomicWrite(candidateKey, key); err != nil {
			return err
		}
		testData = bytes.ReplaceAll(testData, []byte(w.tls.RuntimeCert), []byte(candidateCert))
		testData = bytes.ReplaceAll(testData, []byte(w.tls.RuntimeKey), []byte(candidateKey))
	}

	if w.testConfig != nil {
		candidate := w.runtimePath + CandidateSuffix
		defer func() { _ = os.Remove(candidate) }()
		if err := AtomicWrite(candidate, testData); err != nil {
			return err
		}
		if err := w.testConfig(ctx, candidate); err != nil {
			return err
		}
	}

	// Unknown until all files are in place. A process started in between may
	// read a mix, but it is signaled below: startsAtWrite is sampled last.
	w.materialized = nil
	if w.tls != nil {
		if err := AtomicWrite(w.tls.RuntimeCert, state.cert); err != nil {
			return err
		}
		if err := AtomicWrite(w.tls.RuntimeKey, key); err != nil {
			return err
		}
	}
	if err := AtomicWrite(w.runtimePath, state.config); err != nil {
		return err
	}
	w.startsAtWrite = w.process.Starts()
	w.materialized = state
	return nil
}
