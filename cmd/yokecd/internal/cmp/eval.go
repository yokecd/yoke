package cmp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/home"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/pkg/yoke"
)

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

// ExecuteReq is a single flight evaluation: either an inline module Source or a module Path to load.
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
