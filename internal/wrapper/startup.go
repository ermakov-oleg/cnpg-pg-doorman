package wrapper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
)

// startupRetryInterval is the first delay of WaitForInitialConfig; a var so
// tests can shrink it.
var startupRetryInterval = initialBackoff

// ApplyInitialConfig materializes the rendered config before pg_doorman starts,
// falling back to the image binary when the installed one rejects it. A rejected
// config is not necessarily broken: startup may have installed a binary whose
// config schema differs from the one the controller rendered (e.g. delivery was
// unreachable and an older image binary was used), and serving on the image
// binary beats crash-looping the pod.
//
// seed is the BinaryWatcher seed from EnsureAtStartup; the returned seed is nil
// after a revert, so the watcher re-applies the desired spec through its own
// download-validate-swap path instead of leaving the pod on the image binary.
func ApplyInitialConfig(
	ctx context.Context,
	fw *FileWatcher,
	syncer *BinarySyncer,
	seed []byte,
	logger *slog.Logger,
) ([]byte, error) {
	err := fw.ApplyInitial(ctx)
	if err == nil {
		return seed, nil
	}

	reverted, revertErr := syncer.RevertToImage()
	if revertErr != nil {
		return nil, errors.Join(err, fmt.Errorf("reverting to the image binary: %w", revertErr))
	}
	if !reverted {
		return nil, err
	}

	logger.Error("installed binary rejected the rendered config, retrying with the image binary", "error", err)
	BinaryStale.Set(1)
	if err := fw.ApplyInitial(ctx); err != nil {
		return nil, err
	}
	return nil, nil
}

// WaitForInitialConfig installs the binary and applies the first config,
// retrying with bounded backoff until both succeed. It returns the
// BinaryWatcher seed, or an error only when ctx is done. The mounted Secrets
// may be missing or broken for a while: exiting instead would make the pod
// NotReady and take a healthy PostgreSQL out of the Services.
func WaitForInitialConfig(
	ctx context.Context,
	fw *FileWatcher,
	syncer *BinarySyncer,
	logger *slog.Logger,
) ([]byte, error) {
	backoff := startupRetryInterval
	for {
		seed, err := prepareStart(ctx, fw, syncer, logger)
		if err == nil {
			ConfigStale.Set(0)
			return seed, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		ConfigStale.Set(1)
		logger.Error("pooler is offline: cannot apply the initial config, retrying",
			"error", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*backoffMultiplier, maxBackoff)
	}
}

func prepareStart(
	ctx context.Context,
	fw *FileWatcher,
	syncer *BinarySyncer,
	logger *slog.Logger,
) ([]byte, error) {
	// binary.json comes with the config: without it the sync would pick the
	// image binary and hide the desired one.
	if _, err := os.Stat(fw.sourcePath); err != nil {
		return nil, fmt.Errorf("rendered config is not mounted: %w", err)
	}
	seed, err := syncer.EnsureAtStartup(ctx)
	if err != nil {
		return nil, fmt.Errorf("initial binary sync: %w", err)
	}
	return ApplyInitialConfig(ctx, fw, syncer, seed, logger)
}
