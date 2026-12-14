// Command grepai-adapter serves the OpenAI-compatible embeddings surface that
// grepai talks to, in front of one or two embedding providers.
//
// Startup is deliberately fail-closed: a malformed provider configuration
// exits non-zero rather than serving an endpoint that silently answers
// nothing. Supervisord's restart policy and the wrapper's readiness gate turn
// that exit into something visible, instead of a container that looks healthy
// while every request is refused.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/synergiator/grepai-engine/gateway/adapter"
)

// drainTimeout bounds graceful shutdown. It must stay under supervisord's
// stopwaitsecs, or the supervisor kills the process mid-response.
const drainTimeout = 10 * time.Second

// reloadLoop calls reload for every SIGHUP until ctx ends. Other signals are
// ignored here: shutdown owns them.
//
// A reload that fails is logged and then followed by the next signal, because
// the running configuration is still valid. Exiting on a typo would turn an
// operator's mistake into an outage of the embedding path.
func reloadLoop(ctx context.Context, ch <-chan os.Signal, reload func() error) {
	for {
		select {
		case <-ctx.Done():
			return
		case sig, ok := <-ch:
			if !ok {
				return
			}
			if sig != syscall.SIGHUP {
				continue
			}
			if err := reload(); err != nil {
				log.Printf("grepai-adapter: reload rejected, keeping the running config: %v", err)
				continue
			}
			log.Print("grepai-adapter: pacer config reloaded")
		}
	}
}

func main() {
	if err := run(os.Getenv); err != nil {
		// Log the message only: it is written to avoid echoing secrets.
		log.Printf("grepai-adapter: %v", err)
		os.Exit(1)
	}
}

// run is separated from main so the fail-closed path is testable without
// spawning a process that would exit the test binary.
func run(getenv func(string) string) error {
	cfg, err := adapter.LoadConfig(getenv)
	if err != nil {
		return err
	}

	a, err := adapter.New(cfg)
	if err != nil {
		return err
	}

	// Apply the pacer file now so the configured schedule is live from the first
	// request, and remember the path so SIGHUP can replace it later. This is
	// deliberately after LoadConfig, which already validated the file once: a
	// config that passed there cannot fail here unless the file changed in the
	// window between, in which case failing closed is correct.
	if cfg.PacerFile != "" {
		if err := a.LoadPacerFrom(cfg.PacerFile); err != nil {
			return fmt.Errorf("pacer: %w", err)
		}
	}

	// Bind before announcing readiness, so a caller that sees the log line can
	// actually connect.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.Listen, err)
	}

	srv := &http.Server{
		Handler:           a,
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("adapter listening on %s", cfg.Listen)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(stop)

	// SIGHUP reloads the pacer schedule. It gets its own channel so a reload
	// arriving at the same moment as a shutdown cannot be mistaken for one, and
	// so the two paths never compete for the same buffered slot.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	reloadCtx, stopReload := context.WithCancel(context.Background())
	defer stopReload()
	go reloadLoop(reloadCtx, hup, a.ReloadPacer)

	if a.PacerFile() != "" {
		log.Printf("grepai-adapter: pacer file %s; send SIGHUP to reload", a.PacerFile())
	}

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-stop:
		log.Print("adapter shutting down")
		ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
	}
	return nil
}
