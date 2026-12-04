// Command bordo-supervisor restarts Bordo's own containers on request, so a secret changed in
// Infisical can be applied without a shell on the server. It holds the Docker socket, which is
// root-equivalent on the host: it is opt-in (the "supervisor" Compose profile) and does nothing but
// list and restart four allow-listed services. See internal/supervisor.
//
// Environment:
//
//	BORDO_SUPERVISOR_TOKEN   bearer token callers must send (injected by Varlock; required)
//	BORDO_SUPERVISOR_PORT    listen port (default 7404; the Compose network only, never published)
//	BORDO_DOCKER_SOCKET      Docker socket (default /var/run/docker.sock)
//	BORDO_COMPOSE_PROJECT    Compose project name (default: read from this container's labels)
package main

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

	"github.com/hasangenc0/bordo/agent/internal/supervisor"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv, err := supervisor.New(supervisor.Config{
		Token:      os.Getenv("BORDO_SUPERVISOR_TOKEN"),
		SocketPath: os.Getenv("BORDO_DOCKER_SOCKET"),
		Project:    os.Getenv("BORDO_COMPOSE_PROJECT"),
		Logger:     log,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bordo-supervisor:", err)
		os.Exit(1)
	}
	port := os.Getenv("BORDO_SUPERVISOR_PORT")
	if port == "" {
		port = "7404"
	}
	hs := &http.Server{
		Addr:              ":" + port,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	log.Info("bordo-supervisor listening", "addr", hs.Addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "bordo-supervisor:", err)
		os.Exit(1)
	}
	srv.Wait()
}
