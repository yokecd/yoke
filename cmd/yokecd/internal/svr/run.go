package svr

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/davidmdm/conf"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/home"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasi/host"
	"github.com/yokecd/yoke/internal/xcrypto"
	"github.com/yokecd/yoke/internal/xhttp"
	"github.com/yokecd/yoke/pkg/yoke"
)

type Config struct {
	CacheFS                string
	MaxConcurrency         int
	ModuleAllowList        internal.Globs
	ModuleVerificationKeys xcrypto.PublicKeySet
}

func ConfigFromEnv() (cfg Config) {
	conf.Environ.Var(&cfg.CacheFS, "YOKECD_CACHE_FS", conf.Default(os.TempDir()))
	conf.Environ.Var(&cfg.MaxConcurrency, "YOKECD_MAX_CONCURRENCY", conf.Default(max(runtime.GOMAXPROCS(0), 4)))
	conf.Environ.Var(&cfg.ModuleAllowList, "MODULE_ALLOW_LIST")

	var verificationKeyPath string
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
	defer func() {
		if err != nil {
			logger.Error("program exiting with error", "error", err.Error())
		}
	}()

	if err := conf.Environ.Parse(); err != nil {
		return fmt.Errorf("failed to parse configuration: %w", err)
	}

	const addr = ":3666"

	logger.Info(
		"debug config",
		"cacheFS", cfg.CacheFS,
		"maxConcurrency", cfg.MaxConcurrency,
		"addr", addr,
	)

	client, err := NewClient()
	if err != nil {
		return err
	}

	mods := cache.NewModuleCache(cfg.CacheFS, cfg.ModuleAllowList, cfg.ModuleVerificationKeys)

	svr := http.Server{
		Addr:    addr,
		Handler: Handler(mods, logger, client, NewLimiter(cfg.MaxConcurrency)),
	}

	serverErr := make(chan error, 1)

	go func() {
		defer close(serverErr)
		if err := svr.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		return fmt.Errorf("failed to ListenAndServeTLS: %w", err)

	case <-ctx.Done():
	}

	logger.Info("shutting down YokeCD Server")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return svr.Shutdown(ctx)
}

// NewClient uses the in-cluster config, falling back to the local kubeconfig.
func NewClient() (*k8s.Client, error) {
	restCfg, err := rest.InClusterConfig()
	if err != nil {
		if !errors.Is(err, rest.ErrNotInCluster) {
			return nil, fmt.Errorf("failed to load kubernetes in-cluster config: %w", err)
		}
		if restCfg, err = clientcmd.BuildConfigFromFlags("", home.Kubeconfig); err != nil {
			return nil, fmt.Errorf("failed to get kubernetes config: %w", err)
		}
	}

	client, err := k8s.NewClient(restCfg, "")
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}
	return client, nil
}

type ExecuteReq struct {
	Source        []byte
	ClusterAccess yoke.ClusterAccessParams

	Path         string
	Checksum     string
	Release      string
	Namespace    string
	Args         []string
	Env          map[string]string
	Input        string
	MaxMemoryMib uint32
	Timeout      time.Duration
	Insecure     bool
}

type ExecResponse struct {
	Stdout json.RawMessage
	Stderr string
}

// Limiter bounds concurrent flight evaluations. A nil Limiter is unlimited.
type Limiter chan struct{}

// NewLimiter returns a Limiter allowing n concurrent evaluations; n <= 0 means unlimited.
func NewLimiter(n int) Limiter {
	if n <= 0 {
		return nil
	}
	return make(Limiter, n)
}

// Acquire blocks until a slot is free or ctx ends. The returned release must be called exactly once.
func (l Limiter) Acquire(ctx context.Context) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// Handler serves module executions. limiter bounds in-flight executions; nil is unlimited.
func Handler(mods *cache.ModuleCache, logger *slog.Logger, client *k8s.Client, limiter Limiter) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /memstats", xhttp.MemStatHandler)

	// Host functions carry no per-request state (cluster access is read from the context), so build them once.
	hostFuncs := host.BuildFunctionMap(client)

	mux.HandleFunc("POST /exec", func(w http.ResponseWriter, r *http.Request) {
		release, err := limiter.Acquire(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer release()

		var ex ExecuteReq
		if err := json.NewDecoder(r.Body).Decode(&ex); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		output, err := Eval(r.Context(), mods, client, hostFuncs, ex)
		if err != nil {
			if cache.IsDisallowedModuleError(err) {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		if err := json.NewEncoder(w).Encode(json.RawMessage(output)); err != nil {
			xhttp.AddRequestAttrs(
				r.Context(),
				slog.String("error", fmt.Sprintf("failed to write to http.ResponseWriter: %v", err)),
			)
		}
	})

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})

	handler := xhttp.WithLogger(logger, mux, nil)
	handler = xhttp.WithRecover(handler)

	return handler
}

// Eval loads the requested module from the cache and evaluates the flight.
// Errors for modules rejected by the allow list satisfy cache.IsDisallowedModuleError.
func Eval(ctx context.Context, mods *cache.ModuleCache, client *k8s.Client, hostFuncs map[string]any, ex ExecuteReq) ([]byte, error) {
	attrs := cache.ModuleAttrs{
		MaxMemoryMib:    ex.MaxMemoryMib,
		HostFunctionMap: hostFuncs,
	}

	mod, err := func() (*wasi.Module, error) {
		if len(ex.Source) > 0 {
			return mods.FromSource(ctx, ex.Source, attrs)
		}
		return mods.FromURL(
			ctx,
			cache.FromURLParams{
				URL:      ex.Path,
				Checksum: cmp.Or(ex.Checksum, internal.ChecksumFromPath(ex.Path)),
				Insecure: ex.Insecure,
				Attrs:    attrs,
			},
		)
	}()
	if err != nil {
		return nil, err
	}

	return yoke.EvalFlight(ctx, yoke.EvalParams{
		Client:        client,
		ClusterAccess: ex.ClusterAccess,
		Release:       ex.Release,
		Namespace:     ex.Namespace,
		Flight: yoke.FlightParams{
			Module:  yoke.Module{Instance: mod},
			Args:    ex.Args,
			Env:     ex.Env,
			Input:   strings.NewReader(ex.Input),
			Timeout: ex.Timeout,
		},
	})
}

func Exec(ctx context.Context, ex ExecuteReq) (json.RawMessage, error) {
	defer internal.DebugTimer(ctx, "http::exec")()

	data, err := json.Marshal(ex)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal execute request: %w", err)
	}

	req, err := http.NewRequest("POST", "http://localhost:3666/exec", bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get response: %w", err)
	}
	defer resp.Body.Close()

	result, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("error: %s", result)
	}

	return result, nil
}
