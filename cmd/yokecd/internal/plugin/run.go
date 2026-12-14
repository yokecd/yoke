package plugin

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"text/template"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"

	"github.com/yokecd/yoke/cmd/yokecd/internal/svr"
	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi/host"
)

const annotationArgocdSyncWave string = "argocd.argoproj.io/sync-wave"

func Run(ctx context.Context, cfg Config) (err error) {
	defer internal.DebugTimer(ctx, fmt.Sprintf("evaluating application %s/%s", cfg.Application.Name, cfg.Flight.Wasm))()

	secrets, err := func() (map[string]string, error) {
		if len(cfg.Flight.Refs) == 0 {
			return nil, nil
		}

		rest, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to get in cluster config: %w", err)
		}

		client, err := k8s.NewClient(rest, "")
		if err != nil {
			return nil, fmt.Errorf("failed to instantiate kubernetes clientset: %w", err)
		}

		return LookupSecrets(ctx, client, cfg)
	}()
	if err != nil {
		return err
	}

	data, err := func() ([]byte, error) {
		if cfg.Flight.Build {
			cfg.Flight.Wasm, err = GoBuild(ctx, "")
			if err != nil {
				return nil, fmt.Errorf("failed to build binary: %w", err)
			}
			defer os.Remove(cfg.Flight.Wasm)
		}

		wasmPath, err := WasmPath(cfg.Flight.Wasm, secrets)
		if err != nil {
			return nil, err
		}

		uri, err := url.Parse(wasmPath)
		if err != nil {
			return nil, fmt.Errorf("failed to parse path: %w", err)
		}

		source, err := func() ([]byte, error) {
			if uri.Scheme != "" && uri.Scheme != "file" {
				return nil, nil
			}

			file, err := os.Open(wasmPath)
			if err != nil {
				return nil, fmt.Errorf("failed to open wasm file: %w", err)
			}
			defer file.Close()

			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)

			if _, err := io.Copy(gw, file); err != nil {
				return nil, fmt.Errorf("failed to gzip wasm: %w", err)
			}

			if err := gw.Close(); err != nil {
				return nil, fmt.Errorf("failed to gzip wasm: %w", err)
			}

			return buf.Bytes(), nil
		}()
		if err != nil {
			return nil, fmt.Errorf("failed to get source wasm: %w", err)
		}

		return svr.Exec(ctx, ExecuteReq(cfg, wasmPath, source))
	}()
	if err != nil {
		return fmt.Errorf("failed to execute flight wasm: %w", err)
	}

	resources, err := Render(data, cfg)
	if err != nil {
		return err
	}

	return encodeResources(json.NewEncoder(internal.Stdout(ctx)), resources)
}

// LookupSecrets resolves the `refs` parameter into a name -> value map using the given client.
func LookupSecrets(ctx context.Context, client *k8s.Client, cfg Config) (map[string]string, error) {
	if len(cfg.Flight.Refs) == 0 {
		return nil, nil
	}
	secrets := make(map[string]string, len(cfg.Flight.Refs))
	for name, ref := range cfg.Flight.Refs {
		secret, err := client.Clientset.CoreV1().Secrets(cmp.Or(ref.Namespace, cfg.Namespace)).Get(ctx, ref.Secret, v1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("failed to lookup secret references: failed to get secret reference %q: %w", ref.Secret, err)
		}
		value, ok := secret.Data[ref.Key]
		if !ok {
			return nil, fmt.Errorf("failed to lookup secret references: key %q not present in secret %q", ref.Key, ref.Secret)
		}
		secrets[name] = string(value)
	}
	return secrets, nil
}

// IsRemote reports whether the wasm parameter points to a remote module rather than a file in the repository.
func IsRemote(wasm string) bool {
	for _, prefix := range []string{"http://", "https://", "oci://"} {
		if strings.HasPrefix(wasm, prefix) {
			return true
		}
	}
	return false
}

// WasmPath renders secret refs into http(s) wasm URLs.
func WasmPath(wasm string, secrets map[string]string) (string, error) {
	if !strings.HasPrefix(wasm, "http://") && !strings.HasPrefix(wasm, "https://") {
		return wasm, nil
	}

	tpl, err := template.New("").Option("missingkey=error").Parse(wasm)
	if err != nil {
		return "", fmt.Errorf("failed to get wasm path: invalid template: %w", err)
	}

	var builder strings.Builder
	if err := tpl.Execute(&builder, secrets); err != nil {
		return "", fmt.Errorf("failed to get wasm path: failed to execute template: %w", err)
	}

	return builder.String(), nil
}

// ExecuteReq maps the plugin config onto a module execution request.
func ExecuteReq(cfg Config, wasmPath string, source []byte) svr.ExecuteReq {
	return svr.ExecuteReq{
		Source:       source,
		Path:         wasmPath,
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
	}
}

// Render turns raw flight output into the final resources: sync waves per stage and yoke metadata.
func Render(data []byte, cfg Config) ([]*unstructured.Unstructured, error) {
	stages, err := internal.ParseStages(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse output into valid flight output: %w\n\nGot: %q", err, data)
	}

	addSyncWaveAnnotations(stages)

	resources := stages.Flatten()
	internal.AddYokeMetadata(resources, cfg.Application.Name, cfg.Application.Namespace, "yokecd")

	return resources, nil
}

func addSyncWaveAnnotations(stages internal.Stages) {
	if len(stages) < 2 {
		return
	}

	for i, stage := range stages {
		for _, resource := range stage {
			annotations := resource.GetAnnotations()
			if annotations == nil {
				annotations = make(map[string]string)
			}
			annotations[annotationArgocdSyncWave] = fmt.Sprint(i)
			resource.SetAnnotations(annotations)
		}
	}
}

func encodeResources(out *json.Encoder, resources []*unstructured.Unstructured) error {
	for _, resource := range resources {
		if err := out.Encode(resource); err != nil {
			return err
		}
	}

	return nil
}

// GoBuild builds the go package in dir ("" for the working directory) to a temp wasm file and returns its path.
func GoBuild(ctx context.Context, dir string) (string, error) {
	file, err := os.CreateTemp("", "main.*.wasm")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file to build wasm towards: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("failed to close temp wasm file: %w", err)
	}

	cmd := exec.CommandContext(ctx, "go", "build", "-o", file.Name(), ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")

	if output, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("%w: %s", err, output)
	}

	return file.Name(), nil
}
