package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

const (
	pollIntervalSec       = 2
	binaryPollIntervalSec = 10
)

// The wrapper has no Kubernetes client: the plugin controller renders the
// config into a per-cluster Secret, mounted into this pod. The wrapper only
// supervises pg_doorman, applies mounted config changes, watches the
// instance role, and serves its own health endpoint.
func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: wrapper.ParseLogLevel(os.Getenv("LOG_LEVEL")),
	}))

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	healthPort := envInt("HEALTH_PORT", 8081, logger)
	sourcePath := envOr("CONFIG_SOURCE", wrapper.ConfigSourcePath)
	var tlsPaths *wrapper.TLSPaths
	if cert, key := os.Getenv("TLS_CERT_PATH"), os.Getenv("TLS_KEY_PATH"); cert != "" && key != "" {
		tlsPaths = &wrapper.TLSPaths{
			SourceCert:  cert,
			SourceKey:   key,
			RuntimeCert: wrapper.RuntimeTLSCertPath,
			RuntimeKey:  wrapper.ConvertedTLSKeyPath,
		}
	}

	// The kubelet liveness probe targets this endpoint: it reflects wrapper
	// liveness only, never pg_doorman state (see internal/lifecycle).
	wrapper.Registry.MustRegister(wrapper.NewPoolerUpGauge(wrapper.RuntimeConfigPath))
	go serveHealth(healthPort, logger)

	proc := wrapper.NewProcess(wrapper.RuntimeConfigPath, logger)
	fw := wrapper.NewFileWatcher(sourcePath, wrapper.RuntimeConfigPath, tlsPaths, proc, logger)

	// binary.json ships in the same rendered Secret as the config.
	specSource := filepath.Join(filepath.Dir(sourcePath), wrapper.BinarySpecKey)
	syncer := wrapper.NewBinarySyncer(
		specSource, wrapper.ImageBinaryPath, wrapper.RuntimeBinaryPath, runtime.GOARCH, logger)
	appliedSpec, err := wrapper.WaitForInitialConfig(ctx, fw, syncer, logger)
	if err != nil {
		logger.Info("shutting down before pg_doorman was started")
		return
	}

	procDone := make(chan struct{})
	go func() {
		defer close(procDone)
		if err := proc.RunWithRestart(ctx); err != nil && ctx.Err() == nil {
			logger.Error("pg_doorman run failed", "error", err)
			os.Exit(1)
		}
	}()

	go fw.Run(ctx, pollIntervalSec)

	// A binary change is rare and the spec file is tiny: a slow poll is enough.
	bw := wrapper.NewBinaryWatcher(specSource, syncer, proc, logger)
	bw.Seed(appliedSpec)
	go bw.Run(ctx, binaryPollIntervalSec)

	// Watch the instance role and drop pooler sessions on demotion
	if roleFile := os.Getenv("ROLE_FILE"); roleFile != "" {
		rw := wrapper.NewRoleWatcher(roleFile, proc, logger)
		go rw.Run(ctx, 5)
	}

	<-ctx.Done()
	logger.Info("shutting down, waiting for pg_doorman to exit")
	// The wrapper is PID 1: exiting main kills the container along with pg_doorman,
	// so wait until RunWithRestart observes the process exit.
	<-procDone
}

func serveHealth(port int, logger *slog.Logger) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.Handle(wrapper.PoolerStatusPath, wrapper.PoolerStatusHandler(wrapper.RuntimeConfigPath))
	mux.Handle("/metrics", wrapper.MetricsHandler())
	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("health server failed", "error", err)
		os.Exit(1)
	}
}

func envOr(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}

func envInt(key string, defaultVal int, logger *slog.Logger) int {
	v := os.Getenv(key)
	if v == "" {
		return defaultVal
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		logger.Warn("invalid integer env var, using default", "key", key, "value", v, "default", defaultVal, "error", err)
		return defaultVal
	}
	return i
}
