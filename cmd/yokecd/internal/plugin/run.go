package plugin

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"text/template"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/k8s"
)

const annotationArgocdSyncWave string = "argocd.argoproj.io/sync-wave"

// LookupSecrets resolves the `refs` parameter into a name -> value map using the given client.
func LookupSecrets(ctx context.Context, client *k8s.Client, cfg Config) (map[string]string, error) {
	if len(cfg.Parameters.Refs) == 0 {
		return nil, nil
	}
	secrets := make(map[string]string, len(cfg.Parameters.Refs))
	for name, ref := range cfg.Parameters.Refs {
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
func IsRemote(uri string) bool {
	return slices.ContainsFunc([]string{"http://", "https://", "oci://"}, func(scheme string) bool {
		return strings.HasPrefix(uri, scheme)
	})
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

// InterpretRawOutput turns raw flight output into the final resources: sync waves per stage and yoke metadata.
func InterpretRawOutput(data []byte, cfg Config) ([]*unstructured.Unstructured, error) {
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
