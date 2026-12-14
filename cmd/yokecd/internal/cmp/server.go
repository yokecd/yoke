// Package cmp implements ArgoCD's ConfigManagementPluginService natively, as the yokecd repo-server sidecar.
// Unlike the generic argocd-cmp-server, which extracts the whole repository to disk and fork/execs a plugin per
// application, it reads only the files the application needs straight out of the stream and evaluates flights in-process.
package cmp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/davidmdm/conf"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/yokecd/yoke/cmd/yokecd/internal/plugin"
	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasi/host"
	"github.com/yokecd/yoke/internal/xcrypto"
	"github.com/yokecd/yoke/internal/xhttp"
)

// deadlineMargin leaves room to return a structured error before repo-server gives up on the call.
const deadlineMargin = 100 * time.Millisecond

type Config struct {
	SocketPath             string
	Addr                   string
	Namespace              string
	CacheFS                string
	MaxConcurrency         int
	ModuleAllowList        internal.Globs
	ModuleVerificationKeys xcrypto.PublicKeySet
}

func ConfigFromEnv() (cfg Config) {
	cfg.SocketPath = filepath.Join(cmp.Or(os.Getenv("ARGOCD_PLUGINSOCKFILEPATH"), "/home/argocd/cmp-server/plugins"), "yokecd.sock")
	cfg.Addr = ":3666"
	cfg.Namespace = cmp.Or(os.Getenv("ARGOCD_NAMESPACE"), "default")

	var verificationKeyPath string
	conf.Environ.Var(&cfg.CacheFS, "YOKECD_CACHE_FS", conf.Default(os.TempDir()))
	conf.Environ.Var(&cfg.MaxConcurrency, "YOKECD_MAX_CONCURRENCY", conf.Default(max(runtime.GOMAXPROCS(0), 4)))
	conf.Environ.Var(&cfg.ModuleAllowList, "MODULE_ALLOW_LIST")
	conf.Environ.Var(&verificationKeyPath, "MODULE_VERIFICATION_KEYS_PATH")
	conf.Environ.MustParse()

	if verificationKeyPath != "" {
		fs := conf.MakeParser(conf.MustFSFromRootPath("/"))
		fs.Var(&cfg.ModuleVerificationKeys, verificationKeyPath, conf.JSON[xcrypto.PublicKeySet], conf.Required[xcrypto.PublicKeySet](true))
		fs.MustParse()
	}

	return cfg
}

func Run(ctx context.Context, cfg Config) (err error) {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	client, err := NewClient()
	if err != nil {
		return err
	}

	mods := cache.NewModuleCache(cfg.CacheFS, cfg.ModuleAllowList, cfg.ModuleVerificationKeys)

	if err := os.Remove(cfg.SocketPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove stale socket: %w", err)
	}
	listener, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", cfg.SocketPath, err)
	}
	defer os.Remove(cfg.SocketPath)

	// YOKECD_MAX_CONCURRENCY bounds evaluations and go builds across all GenerateManifest calls.
	limiter := NewLimiter(cfg.MaxConcurrency)

	grpcServer := newGRPCServer(&service{
		mods:      mods,
		client:    client,
		hostFuncs: host.BuildFunctionMap(client),
		limiter:   limiter,
		namespace: cfg.Namespace,
		logger:    logger,
	})

	// Probes only: flights are evaluated in-process, and an unauthenticated endpoint running arbitrary wasm
	// with this service account is not worth exposing.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /memstats", xhttp.MemStatHandler)
	httpServer := &http.Server{Addr: cfg.Addr, Handler: mux}

	logger.Info(
		"starting yokecd cmp server",
		"socket", cfg.SocketPath,
		"addr", cfg.Addr,
		"cacheFS", cfg.CacheFS,
		"maxConcurrency", cfg.MaxConcurrency,
	)

	errs := make(chan error, 2)
	go func() { errs <- grpcServer.Serve(listener) }()
	go func() {
		if err := httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()

	select {
	case err = <-errs:
		err = fmt.Errorf("server failed: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down yokecd cmp server")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stopped := make(chan struct{})
	go func() { grpcServer.GracefulStop(); close(stopped) }()
	select {
	case <-stopped:
	case <-shutdownCtx.Done():
		grpcServer.Stop()
	}

	return errors.Join(err, httpServer.Shutdown(shutdownCtx))
}

func newGRPCServer(svc *service) *grpc.Server {
	server := grpc.NewServer(
		grpc.ForceServerCodecV2(codec{}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second}),
		grpc.MaxRecvMsgSize(100<<20),
		// Stop and GracefulStop return only once handlers have exited, so in-flight renders finish their cleanup (temp dirs, limiter slots).
		grpc.WaitForHandlers(true),
		// grpc-go does not recover handler panics: one bad request would take every in-flight render down with it.
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
			defer func() {
				if r := recover(); r != nil {
					func() {
						defer func() { _ = recover() }() // a panicking logger must not undo the recovery
						svc.logger.Error("panic in grpc handler", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
					}()
					err = status.Errorf(codes.Internal, "panic: %v", r)
				}
			}()
			return handler(srv, ss)
		}),
	)
	server.RegisterService(&serviceDesc, svc)
	return server
}

type service struct {
	mods      *cache.ModuleCache
	client    *k8s.Client
	hostFuncs map[string]any
	limiter   Limiter
	namespace string
	logger    *slog.Logger
}

var _ pluginService = (*service)(nil)

// eval is Eval, a var so tests can make it panic.
var eval = Eval

// withSlot runs fn holding one of the YOKECD_MAX_CONCURRENCY slots. The slot is released even if fn panics:
// the stream interceptor recovers panics, and a leaked slot would wedge the pod while /health stays green.
func (s *service) withSlot(ctx context.Context, fn func() error) error {
	release, err := s.limiter.Acquire(ctx)
	if err != nil {
		return status.FromContextError(err).Err()
	}
	defer release()
	return fn()
}

func (*service) checkPluginConfiguration(*empty) (*checkPluginConfigurationResponse, error) {
	// Discovery is not configured: applications select the plugin by name.
	return &checkPluginConfigurationResponse{}, nil
}

func (*service) getParametersAnnouncement(stream grpc.ServerStream) error {
	var req appStreamRequest
	if err := stream.RecvMsg(&req); err != nil {
		return err
	}
	if err := newRepoStream(stream).drain(); err != nil {
		return err
	}
	return stream.SendMsg(&parametersAnnouncementResponse{})
}

func (s *service) generateManifest(stream grpc.ServerStream) (err error) {
	start := time.Now()

	ctx := stream.Context()
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-deadlineMargin))
		defer cancel()
	}

	var req appStreamRequest
	if err := stream.RecvMsg(&req); err != nil {
		return err
	}

	repo := newRepoStream(stream)
	// Whatever happens below, consume the rest of the stream before returning (see drain).
	defer func() { _ = repo.drain() }()

	if req.Metadata == nil {
		return status.Error(codes.InvalidArgument, "first message must be the request metadata")
	}
	md := req.Metadata

	defer func() {
		attrs := []any{"app", md.AppName, "path", md.AppRelPath, "duration", time.Since(start).String()}
		if err != nil {
			s.logger.Error("generate manifest", append(attrs, "error", err.Error())...)
			return
		}
		s.logger.Info("generate manifest", attrs...)
	}()

	manifests, err := s.render(ctx, md, repo)
	if err != nil {
		return err
	}

	return stream.SendMsg(&manifestResponse{Manifests: manifests})
}

func (s *service) render(ctx context.Context, md *manifestRequestMetadata, repo *repoStream) ([]string, error) {
	env := map[string]string{}
	// Like argocd-cmp-server, which runs the plugin with its own environment plus the request's:
	// ARGOCD_ENV_* set on the container reach every flight, and the request overrides them.
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "ARGOCD_ENV_") {
			env[k] = v
		}
	}
	for _, e := range md.Env {
		env[e.Name] = e.Value
	}
	// Set last: the request must not choose the namespace secret refs default to.
	env["ARGOCD_NAMESPACE"] = s.namespace

	// First pass: validate the parameters and learn which inputFiles are actually read.
	var inputFiles []string
	cfg, err := plugin.ConfigFromMap(env, func(name string) ([]byte, error) {
		inputFiles = append(inputFiles, name)
		return []byte("{}"), nil
	})
	if err != nil {
		return nil, err
	}

	wanted := map[string]int64{}
	for _, name := range inputFiles {
		p, err := repoPath(md.AppRelPath, name)
		if err != nil {
			return nil, err
		}
		wanted[p] = maxInputFileSize
	}

	var wasmPath string
	if !cfg.Flight.Build && !plugin.IsRemote(cfg.Flight.Wasm) {
		if wasmPath, err = repoPath(md.AppRelPath, cfg.Flight.Wasm); err != nil {
			return nil, err
		}
		wanted[wasmPath] = maxWasmSize
	}

	if cfg.Flight.Build && !filepath.IsLocal(filepath.Clean(md.AppRelPath)) {
		return nil, fmt.Errorf("illegal app path %q", md.AppRelPath)
	}

	var (
		files      map[string][]byte
		sawSymlink bool
		repoDir    string // extracted repository, if any
		spooled    spool
	)
	defer func() {
		if repoDir != "" {
			_ = os.RemoveAll(repoDir)
		}
		// Detach first: generateManifest drains the stream after render returns, and must not write to a closed spool.
		repo.spoolTo(nil)
		_ = spooled.Close()
	}()

	switch {
	case cfg.Flight.Build:
		// Mode 3: go build needs the full source tree on disk.
		repoDir, err = extract(repo)
	case len(wanted) > 0:
		// Mode 2: pick the needed files out of the stream in memory.
		// The compressed stream is spooled (in memory up to spoolMemoryLimit) until they are all found, so that a file
		// reached through a symlink (seen as missing by scanFiles) can still be resolved by extracting the repository below.
		repo.spoolTo(&spooled)
		if files, sawSymlink, err = scanFiles(repo, wanted); err == nil && len(files) == len(wanted) {
			repo.spoolTo(nil)
			_ = spooled.Close()
		}
	default:
		// Mode 1: nothing to read; the stream is only hashed and discarded.
	}
	if err != nil {
		return nil, err
	}

	if err := repo.drain(); err != nil {
		return nil, fmt.Errorf("failed to receive repository stream: %w", err)
	}
	if err := repo.verify(md.Checksum); err != nil {
		return nil, err
	}

	if !cfg.Flight.Build && len(files) < len(wanted) && sawSymlink {
		// scanFiles reached the end without finding everything, and a missing file may be behind a symlink:
		// extract the spooled repository and resolve the paths on disk. Without symlinks, missing is missing.
		r, err := spooled.Reader()
		if err != nil {
			return nil, err
		}
		if repoDir, err = extract(r); err != nil {
			return nil, err
		}
	}
	// Release the spooled archive before acquiring an evaluation slot so queued renders don't hold it in memory.
	repo.spoolTo(nil)
	_ = spooled.Close()

	readFile := func(p string) ([]byte, error) {
		data, ok := files[p]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return data, nil
	}
	if repoDir != "" {
		root, err := os.OpenRoot(repoDir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		readFile = root.ReadFile
	}

	if len(inputFiles) > 0 {
		cfg, err = plugin.ConfigFromMap(env, func(name string) ([]byte, error) {
			p, err := repoPath(md.AppRelPath, name)
			if err != nil {
				return nil, err
			}
			return readFile(p)
		})
		if err != nil {
			return nil, err
		}
	}

	var source []byte
	switch {
	case cfg.Flight.Build:
		// go build is the heaviest step in the pod: it shares the evaluation slots.
		var wasm string
		if err := s.withSlot(ctx, func() (err error) {
			if wasm, err = plugin.GoBuild(ctx, filepath.Join(repoDir, md.AppRelPath)); err != nil {
				return fmt.Errorf("failed to build binary: %w", err)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		defer os.Remove(wasm)
		if source, err = os.ReadFile(wasm); err != nil {
			return nil, err
		}
	case wasmPath != "":
		if source, err = readFile(wasmPath); err != nil {
			return nil, fmt.Errorf("failed to open wasm file %q: %w", cfg.Flight.Wasm, err)
		}
	}

	secrets, err := plugin.LookupSecrets(ctx, s.client, cfg)
	if err != nil {
		return nil, err
	}

	path, err := plugin.WasmPath(cfg.Flight.Wasm, secrets)
	if err != nil {
		return nil, err
	}

	// The stream is fully drained by now: only the evaluation itself holds a slot.
	var output []byte
	if err := s.withSlot(ctx, func() (err error) {
		if output, err = eval(ctx, s.mods, s.client, s.hostFuncs, ExecuteReq{
			Source:       source,
			Path:         path,
			Release:      cfg.Application.Name,
			Namespace:    cfg.Application.Namespace,
			Args:         cfg.Flight.Args,
			Env:          cfg.Env,
			Input:        cfg.Flight.Input,
			MaxMemoryMib: cfg.Flight.MaxMemoryMib,
			Timeout:      cfg.Flight.Timeout,
			Checksum:     cfg.Flight.Checksum,
			ClusterAccess: host.ClusterAccessParams{
				Enabled:          cfg.Flight.ClusterAccess,
				ResourceMatchers: cfg.Flight.ResourceMatchers,
			},
			Insecure: cfg.Flight.Insecure,
		}); err != nil {
			if cache.IsDisallowedModuleError(err) {
				return status.Errorf(codes.PermissionDenied, "failed to execute flight wasm: %v", err)
			}
			return fmt.Errorf("failed to execute flight wasm: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	resources, err := plugin.Render(output, cfg)
	if err != nil {
		return nil, err
	}

	manifests := make([]string, len(resources))
	for i, resource := range resources {
		data, err := json.Marshal(resource)
		if err != nil {
			return nil, err
		}
		manifests[i] = string(data)
	}
	return manifests, nil
}
