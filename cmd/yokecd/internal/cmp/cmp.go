package cmp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/emptypb"

	pluginpb "github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin"
	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin/pluginconnect"
	"github.com/yokecd/yoke/cmd/yokecd/internal/plugin"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/xhttp"
	"github.com/yokecd/yoke/pkg/yoke"
)

type Service struct {
	ModuleCache *cache.ModuleCache
	Client      *k8s.Client
	HostFuncs   map[string]any
	Namespace   string
	Logger      *slog.Logger
}

var _ pluginconnect.ConfigManagementPluginServiceHandler = (*Service)(nil)

func (*Service) CheckPluginConfiguration(context.Context, *emptypb.Empty) (*pluginpb.CheckPluginConfigurationResponse, error) {
	// Discovery is not configured: applications select the plugin by name.
	return &pluginpb.CheckPluginConfigurationResponse{}, nil
}

func (*Service) GetParametersAnnouncement(_ context.Context, stream pluginconnect.ConfigManagementPluginServiceGetParametersAnnouncementServerStream) (*pluginpb.ParametersAnnouncementResponse, error) {
	for {
		if _, err := stream.Receive(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return &pluginpb.ParametersAnnouncementResponse{}, nil
}

func UnwrapStream(stream pluginconnect.ConfigManagementPluginServiceGenerateManifestServerStream) (*ApplicationRenderRequest, error) {
	req, err := stream.Receive()
	if err != nil {
		return nil, fmt.Errorf("unexpected error reading start of stream: %w", err)
	}
	metadata := req.GetMetadata()
	if metadata == nil {
		return nil, fmt.Errorf("expected metadata as first request message but did not")
	}

	hash := sha256.New()

	tgz := &ChunkReader{AppStreamRequestSource: stream}

	return &ApplicationRenderRequest{
		Metadata: metadata,
		RepoTGZ:  io.TeeReader(tgz, hash),
		hash:     hash,
	}, nil
}

func (svc *Service) GenerateManifest(ctx context.Context, stream pluginconnect.ConfigManagementPluginServiceGenerateManifestServerStream) (_ *pluginpb.ManifestResponse, err error) {
	defer func() {
		if err == nil {
			return
		}
		if _, ok := errors.AsType[*connect.Error](err); ok {
			return
		}
		code := func() connect.Code {
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				return connect.CodeDeadlineExceeded
			case errors.Is(err, context.Canceled):
				return connect.CodeCanceled
			default:
				return connect.CodeInternal
			}
		}()
		err = connect.Errorf(code, "%v", err).WithCause(err)
	}()

	// Like the stock argocd-cmp-server, give up slightly before the caller's deadline so that we have time to
	// send back a descriptive error instead of the caller only seeing its own "context deadline exceeded".
	// See cmpTimeoutBuffer in https://github.com/argoproj/argo-cd/blob/6b68d810e43ca3f7d541ff6285c09fa96d1ecb1a/cmpserver/plugin/plugin.go#L38-L40
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-100*time.Millisecond))
		defer cancel()
	}

	request, err := UnwrapStream(stream)
	if err != nil {
		return nil, fmt.Errorf("failed to unwrap srteam: %w", err)
	}

	xhttp.AddRequestAttrs(ctx, slog.String("checksum", request.Metadata.Checksum))

	// Make sure that the request stream is completely read so that we can send our response.
	defer io.Copy(io.Discard, request.RepoTGZ)

	if path.IsAbs(request.Metadata.AppRelPath) {
		return nil, fmt.Errorf("application relPath cannot be absolute")
	}

	env := map[string]string{}
	for _, envvar := range os.Environ() {
		if !strings.HasPrefix(envvar, "ARGOCD_ENV_") {
			continue
		}
		if key, value, ok := strings.Cut(envvar, "="); ok {
			env[key] = value
		}
	}
	for _, e := range request.Metadata.Env {
		env[e.Name] = e.Value
	}
	env["ARGOCD_NAMESPACE"] = svc.Namespace

	cfg, err := plugin.ConfigFromMap(env)
	if err != nil {
		return nil, err
	}

	execParams := ExecuteReq{
		ClusterAccess: yoke.ClusterAccessParams{
			Enabled:          cfg.Parameters.ClusterAccess,
			ResourceMatchers: cfg.Parameters.ResourceMatchers,
		},
		Checksum:     cfg.Parameters.Checksum,
		Release:      cfg.Application.Name,
		Namespace:    cfg.Application.Namespace,
		Args:         cfg.Parameters.Args,
		Env:          cfg.Env,
		MaxMemoryMib: cfg.Parameters.MaxMemoryMib,
		Timeout:      cfg.Parameters.Timeout,
		Insecure:     cfg.Parameters.Insecure,
	}

	switch {
	case cfg.Parameters.Build:
		{
			dir, err := extract(request.RepoTGZ)
			if err != nil {
				return nil, fmt.Errorf("failed to extract source repo: %w", err)
			}
			defer os.RemoveAll(dir)

			wasmFile, err := plugin.GoBuild(ctx, filepath.Join(dir, request.Metadata.AppRelPath))
			if err != nil {
				return nil, fmt.Errorf("failed to build wasm asset: %w", err)
			}
			defer os.Remove(wasmFile)

			execParams.Source, err = os.ReadFile(wasmFile)
			if err != nil {
				return nil, fmt.Errorf("failed to read built wasm file: %w", err)
			}

			execParams.Input, err = func() (string, error) {
				if cfg.Parameters.Input != "" {
					return cfg.Parameters.Input, nil
				}
				root, err := os.OpenRoot(filepath.Join(dir, request.Metadata.AppRelPath))
				if err != nil {
					return "", fmt.Errorf("failed to open os root: %w", err)
				}
				defer root.Close()
				return cfg.Parameters.GetInput(root.ReadFile)
			}()
			if err != nil {
				return nil, fmt.Errorf("failed to calculate input: %w", err)
			}
		}
	default:
		{
			filepaths := slices.Clone(cfg.Parameters.InputFiles)
			if !plugin.IsRemote(cfg.Parameters.Wasm) {
				filepaths = append(filepaths, cfg.Parameters.Wasm)
			}
			for i, path := range filepaths {
				filepaths[i] = filepath.Join(request.Metadata.AppRelPath, path)
			}

			files, err := scanFiles(request.RepoTGZ, filepaths)
			if err != nil {
				return nil, fmt.Errorf("failed to read files from tgz stream: %w", err)
			}

			execParams.Input, err = cfg.Parameters.GetInput(func(name string) ([]byte, error) {
				data, ok := files[path.Join(request.Metadata.AppRelPath, name)]
				if !ok {
					return nil, fs.ErrNotExist
				}
				return data, nil
			})
			if err != nil {
				return nil, fmt.Errorf("failed to calculate input: %w", err)
			}

			if wasmPath := cfg.Parameters.Wasm; plugin.IsRemote(wasmPath) {
				secrets, err := plugin.LookupSecrets(ctx, svc.Client, cfg)
				if err != nil {
					return nil, fmt.Errorf("failed to lookup secrets: %w", err)
				}
				execParams.Path, err = plugin.WasmPath(wasmPath, secrets)
				if err != nil {
					return nil, fmt.Errorf("failed to construct wasm path: %w", err)
				}
			} else {
				data, ok := files[path.Join(request.Metadata.AppRelPath, wasmPath)]
				if !ok {
					return nil, fmt.Errorf("failed to find wasm file: %s", path.Join(request.Metadata.AppRelPath, wasmPath))
				}
				execParams.Source = data
			}
		}
	}

	if expected := request.Metadata.Checksum; expected != "" {
		actual, err := request.Hash()
		if err != nil {
			return nil, fmt.Errorf("failed to get hash of stream: %w", err)
		}
		if !strings.EqualFold(actual, expected) {
			return nil, fmt.Errorf("failed to verify stream checksum: expected %s but got %s", expected, actual)
		}
	}

	output, err := svc.Eval(ctx, execParams)
	if err != nil {
		if cache.IsDisallowedModuleError(err) {
			return nil, connect.Errorf(connect.CodePermissionDenied, "failed to execute flight wasm: %v", err).WithCause(err)
		}
		return nil, fmt.Errorf("failed to execute flight wasm: %w", err)
	}

	resources, err := plugin.InterpretRawOutput(output, cfg)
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

	return &pluginpb.ManifestResponse{Manifests: manifests}, nil
}
