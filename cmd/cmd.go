// Package cmd implements the volsync-ui command line: `serve` (the default)
// and `version`.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RPCU/volsync-ui/internal/auth"
	"github.com/RPCU/volsync-ui/internal/config"
	"github.com/RPCU/volsync-ui/internal/demo"
	"github.com/RPCU/volsync-ui/internal/kube"
	"github.com/RPCU/volsync-ui/internal/restic"
	"github.com/RPCU/volsync-ui/internal/server"
)

// Version and Commit are set at build time with -ldflags -X.
var (
	Version = "dev"
	Commit  = "unknown"
)

// Execute runs the command named by args and returns the process exit code.
func Execute(args []string) int {
	command := "serve"
	if len(args) > 0 {
		command = args[0]
	}
	switch command {
	case "serve":
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		if err := serve(log); err != nil {
			log.Error("stopped", "error", err)
			return 1
		}
		return 0
	case "version":
		fmt.Printf("volsync-ui %s (%s)\n", Version, Commit)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "Usage: volsync-ui [serve|version]\n\nSettings are VOLSYNC_UI_* environment variables, see the README.")
		return 2
	}
}

func newServer(ctx context.Context, cfg config.Config, log *slog.Logger) (*server.Server, error) {
	if cfg.Demo {
		d := demo.New()
		return server.New(cfg, log, d, d, nil)
	}
	cluster, err := kube.InCluster()
	if err != nil {
		return nil, err
	}
	store, err := restic.New(cfg)
	if err != nil {
		return nil, err
	}
	a, err := auth.New(cfg, log)
	if err != nil {
		return nil, err
	}
	go cluster.CleanLeftovers(ctx, log)
	go cluster.RunRestores(ctx, log, store)
	return server.New(cfg, log, cluster, store, a)
}

func serve(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	srv, err := newServer(ctx, cfg, log)
	if err != nil {
		return err
	}
	go srv.Warm(ctx)
	h := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		// Longer than a write waits for the storage; downloads lift it.
		WriteTimeout: 6 * time.Minute,
		IdleTimeout:  time.Minute,
		ErrorLog:     slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	errCh := make(chan error, 1)
	go func() { errCh <- h.ListenAndServe() }()
	log.Info("serving", "addr", h.Addr, "demo", cfg.Demo, "version", Version, "commit", Commit)
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdown, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := h.Shutdown(shutdown); errors.Is(err, context.DeadlineExceeded) {
		log.Warn("a download was cut by the shutdown")
	}
	return nil
}
