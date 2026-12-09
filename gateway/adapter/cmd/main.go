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
