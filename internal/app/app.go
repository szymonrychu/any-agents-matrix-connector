// Package app runs the connector: the cluster objects, a sync loop for each connector object, and
// the tools, upload and metrics ports.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"k8s.io/client-go/rest"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/files"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/health"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/metrics"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/objects"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/tools"
)

const (
	headerTimeout = 10 * time.Second
	idleTimeout   = 2 * time.Minute
	// A send that Matrix makes retry takes long; the gateway gives a tool call 60 s.
	toolsReadTimeout  = 30 * time.Second
	toolsWriteTimeout = 2 * time.Minute
)

type port struct {
	name, addr string
	srv        *http.Server
}

func newPort(name, addr string, h http.Handler) port {
	return port{name, addr, &http.Server{Handler: h, ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout}}
}

// Run serves until ctx ends (it returns nil then), or a port or the cache of the objects fails.
// Without kube there are no objects: only the metrics port answers, and it is never ready.
func Run(ctx context.Context, cfg config.Config, kube *rest.Config) error {
	m := metrics.New()
	ready := func(context.Context) error { return errors.New("no cluster configuration") }
	var parts []func(context.Context) error
	var ports []port
	if kube != nil {
		store, err := objects.Open(ctx, objects.Options{Config: kube, Namespaces: cfg.Namespaces})
		if err != nil {
			return err
		}
		ready = store.Ready
		op := operator.New(cfg.OperatorURL)
		sup := newSupervisor(store, op, m)
		uploads := files.New(cfg.FilesURL, store, sup, m)
		toolsPort := newPort("tools", cfg.ToolsAddr, tools.NewServer(cfg.ToolsToken,
			&tools.Resolver{Directory: store, Operator: op, Clients: sup}, tools.NewChat(m), uploads))
		toolsPort.srv.ReadTimeout, toolsPort.srv.WriteTimeout = toolsReadTimeout, toolsWriteTimeout
		// No time limit of the server on the upload port: an upload sets its own.
		ports = append(ports, toolsPort, newPort("files", cfg.FilesAddr, uploads.Handler()))
		parts = append(parts, store.Run, sup.run)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	mux.Handle("/", health.Handler(ready))
	return serve(ctx, cfg.ShutdownGrace, append(ports, newPort("metrics", cfg.MetricsAddr, mux)), parts)
}

// serve runs the parts behind the ports. At the end it stops the parts first and then the ports,
// all within grace.
func serve(ctx context.Context, grace time.Duration, ports []port, parts []func(context.Context) error) error {
	failed := make(chan error, len(ports)+len(parts))
	for i, p := range ports {
		l, err := new(net.ListenConfig).Listen(ctx, "tcp", p.addr)
		if err != nil {
			for _, open := range ports[:i] {
				_ = open.srv.Close()
			}
			return fmt.Errorf("%s port: %w", p.name, err)
		}
		go func() {
			if err := p.srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("%s port: %w", p.name, err)
			}
		}()
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	for _, part := range parts {
		wg.Go(func() {
			if err := part(running); err != nil {
				failed <- err
			}
		})
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	deadline, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	stop()
	ended := make(chan struct{})
	go func() {
		wg.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-deadline.Done():
		slog.Warn("not every part ended in time")
	}
	for _, p := range ports {
		if p.srv.Shutdown(deadline) != nil {
			_ = p.srv.Close()
		}
	}
	return err
}
