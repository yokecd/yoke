package cmp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	corev1 "k8s.io/api/core/v1"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/x"
)

func buildFlight(t testing.TB) []byte { return buildMod(t, "flight") }

// buildMod compiles ../testing/mods/<name> to wasm.
func buildMod(t testing.TB, name string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), name+".wasm")
	require.NoError(t, x.X("go build -o "+out+" ../testing/mods/"+name, x.Env("GOOS=wasip1", "GOARCH=wasm")))
	wasm, err := os.ReadFile(out)
	require.NoError(t, err)
	return wasm
}

func configMaps(t *testing.T, resp *manifestResponse) map[string]corev1.ConfigMap {
	t.Helper()
	require.Empty(t, resp.SourceType)
	result := map[string]corev1.ConfigMap{}
	for _, manifest := range resp.Manifests {
		var cm corev1.ConfigMap
		require.NoError(t, json.Unmarshal([]byte(manifest), &cm))
		require.Equal(t, "yokecd", cm.Labels[internal.LabelManagedBy])
		require.Equal(t, "test", cm.Annotations[internal.AnnotationYokeRelease])
		require.Equal(t, "foo", cm.Annotations[internal.AnnotationYokeNamespace])
		result[cm.Name] = cm
	}
	return result
}

func TestServerE2E(t *testing.T) {
	wasm := buildFlight(t)

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(wasm) }))
	defer remote.Close()

	conn := startServer(t, nil)

	repo := makeTgz(t,
		tarEntry{Name: "apps/demo/flight.wasm", Body: wasm},
		tarEntry{Name: "apps/demo/values.yaml", Body: []byte("foo:\n  hello: world\n")},
		tarEntry{Name: "apps/shared/extra.json", Body: []byte(`{"bar": {"potato": "farm"}}`)},
		tarEntry{Name: "apps/demo/blob.bin", Body: padding(1 << 20)},
		tarEntry{Name: "apps/build/values.yaml", Body: []byte("a: b\n")},
		tarEntry{Name: "apps/build/go.mod", Body: []byte("module build\n\ngo 1.24\n")},
		tarEntry{Name: "apps/build/main.go", Body: []byte(`package main

import "fmt"

func main() { fmt.Println(` + "`" + `[{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"built"}}]` + "`" + `) }
`)},
	)

	t.Run("CheckPluginConfiguration", func(t *testing.T) {
		resp := &checkPluginConfigurationResponse{IsDiscoveryConfigured: true, ProvideGitCreds: true}
		require.NoError(t, conn.Invoke(t.Context(), "/"+serviceName+"/CheckPluginConfiguration", &empty{}, resp))
		require.Equal(t, &checkPluginConfigurationResponse{}, resp)
	})

	t.Run("GetParametersAnnouncement", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var resp parametersAnnouncementResponse
		require.NoError(t, call(ctx, conn, "GetParametersAnnouncement", &manifestRequestMetadata{AppRelPath: "apps/demo"}, repo, 1024, &resp))
	})

	t.Run("local wasm with inputFiles", func(t *testing.T) {
		for _, chunkSize := range []int{1024, 256 << 10} {
			resp, err := generate(t, conn, &manifestRequestMetadata{
				AppName:    "demo",
				AppRelPath: "apps/demo",
				Checksum:   checksum(repo),
				Env: appEnv(params(t,
					map[string]any{"name": "wasm", "string": "flight.wasm"},
					map[string]any{"name": "inputFiles", "array": []string{"values.yaml", "../shared/extra.json"}},
				)),
			}, repo, chunkSize)
			require.NoError(t, err)

			cms := configMaps(t, resp)
			require.Equal(t, map[string]string{"hello": "world"}, cms["foo"].Data)
			require.Equal(t, map[string]string{"potato": "farm"}, cms["bar"].Data)
			require.Len(t, cms, 2)
		}
	})

	t.Run("remote wasm with input", func(t *testing.T) {
		resp, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": remote.URL + "/flight.wasm"},
				map[string]any{"name": "input", "string": `{"one": {"a": "b"}}`},
			)),
		}, repo, 64<<10)
		require.NoError(t, err)
		require.Equal(t, []string{"one"}, slices.Collect(func(yield func(string) bool) {
			for name := range configMaps(t, resp) {
				yield(name)
			}
		}))
	})

	t.Run("build mode", func(t *testing.T) {
		resp, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/build",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "build", "string": "true"},
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, repo, 64<<10)
		require.NoError(t, err)
		require.Contains(t, configMaps(t, resp), "built")

		_, err = generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/build",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "build", "string": "true"},
				map[string]any{"name": "inputFiles", "array": []string{"missing.yaml"}},
			)),
		}, repo, 64<<10)
		require.ErrorContains(t, err, "could not read file 'missing.yaml'")
	})

	t.Run("flight error is returned to the client", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "flight.wasm"},
				map[string]any{"name": "input", "string": `not json`},
			)),
		}, repo, 64<<10)
		require.ErrorContains(t, err, "failed to execute flight wasm")
	})

	t.Run("deadline leaves room for a structured error", func(t *testing.T) {
		hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer hang.Close()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		var resp manifestResponse
		err := call(ctx, conn, "GenerateManifest", &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Env:        appEnv(params(t, map[string]any{"name": "wasm", "string": hang.URL + "/flight.wasm"})),
		}, repo, 64<<10, &resp)

		// The server's own structured error (grpc keeps the DeadlineExceeded code), not the client-side deadline.
		require.Equal(t, codes.DeadlineExceeded, status.Code(err), err)
		require.ErrorContains(t, err, "failed to execute flight wasm: failed to load remote wasm")
	})
}
