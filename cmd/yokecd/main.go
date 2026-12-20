package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/davidmdm/x/xcontext"

	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp"
	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin/pluginconnect"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasi/host"
	"github.com/yokecd/yoke/internal/xhttp"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg := GetConfig()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	ctx, cancel := xcontext.WithSignalCancelation(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	client, err := cmp.NewClient()
	if err != nil {
		return err
	}

	mods := cache.NewModuleCache(cfg.CacheLRUCapacity, cfg.CacheFS, cfg.ModuleAllowList, cfg.ModuleVerificationKeys)

	if err := os.Remove(cfg.SocketPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove stale socket: %w", err)
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /memstats", xhttp.MemStatHandler)

	dispatcher := connect.NewServer()

	pluginconnect.RegisterConfigManagementPluginServiceHandler(dispatcher, &cmp.Service{
		ModuleCache: mods,
		Client:      client,
		HostFuncs:   host.BuildFunctionMap(client),
		Namespace:   cfg.Namespace,
		Logger:      logger,
	})

	connecthttp.Mount(mux, dispatcher)

	handler := xhttp.WithLogger(logger, mux, nil)
	handler = xhttp.WithRecover(handler)

	svr := http.Server{
		Handler: handler,
		Protocols: func() *http.Protocols {
			protos := new(http.Protocols)
			protos.SetHTTP1(true)
			protos.SetUnencryptedHTTP2(true)
			return protos
		}(),
	}

	listener, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", cfg.SocketPath, err)
	}
	defer os.Remove(cfg.SocketPath)

	serveErr := make(chan error, 1)

	go func() {
		logger.Info("starting service", "addr", listener.Addr().String())
		if err := svr.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("failed to serve: %w", err)
	case <-ctx.Done():
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := svr.Shutdown(ctx); err != nil {
		return fmt.Errorf("failed to shutdown: %w", err)
	}

	return nil
}
