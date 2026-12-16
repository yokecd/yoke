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

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	corev1 "k8s.io/api/core/v1"

	cmppb "github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin"
	"github.com/yokecd/yoke/internal"
)

func buildFlight(t testing.TB) []byte { return buildMod(t, "flight") }

func configMaps(t *testing.T, resp *cmppb.ManifestResponse) map[string]corev1.ConfigMap {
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
		resp, err := conn.CheckPluginConfiguration(t.Context(), &emptypb.Empty{})
		require.NoError(t, err)
		require.False(t, resp.IsDiscoveryConfigured)
		require.False(t, resp.ProvideGitCreds)
	})

	t.Run("GetParametersAnnouncement", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		stream, err := conn.GetParametersAnnouncement(ctx)
		_, err = sendRepo(stream, err, &cmppb.ManifestRequestMetadata{AppRelPath: "apps/demo"}, repo, 1024)
		require.NoError(t, err)
	})

	t.Run("local wasm with inputFiles", func(t *testing.T) {
		for _, chunkSize := range []int{1024, 256 << 10} {
			resp, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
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
		resp, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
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
		resp, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/build",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "build", "string": "true"},
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, repo, 64<<10)
		require.NoError(t, err)
		require.Contains(t, configMaps(t, resp), "built")

		_, err = generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/build",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "build", "string": "true"},
				map[string]any{"name": "inputFiles", "array": []string{"missing.yaml"}},
			)),
		}, repo, 64<<10)
		require.ErrorContains(t, err, "could not read file 'missing.yaml'")
	})

	t.Run("build mode leaves nothing behind", func(t *testing.T) {
		// Set after startServer: the socket must not land in a long temp path.
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)

		for _, input := range []string{"values.yaml", "missing.yaml"} {
			_, _ = generate(t, conn, &cmppb.ManifestRequestMetadata{
				AppRelPath: "apps/build",
				Checksum:   checksum(repo),
				Env: appEnv(params(t,
					map[string]any{"name": "build", "string": "true"},
					map[string]any{"name": "inputFiles", "array": []string{input}},
				)),
			}, repo, 64<<10)
		}

		// Repositories are extracted under <tmp>/repo; the directory itself may stay, but must be empty.
		entries, err := os.ReadDir(tmp)
		require.NoError(t, err)
		for _, entry := range entries {
			require.Equal(t, "repo", entry.Name(), "unexpected leftover in temp dir (built wasm?)")
		}
		left, err := os.ReadDir(filepath.Join(tmp, "repo"))
		require.NoError(t, err)
		require.Empty(t, left, "extracted repositories must be removed")
	})

	t.Run("flight error is returned to the client", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(repo),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "flight.wasm"},
				map[string]any{"name": "input", "string": `not json`},
			)),
		}, repo, 64<<10)
		require.ErrorContains(t, err, "failed to execute flight wasm")
	})

	t.Run("flight timeout is reported to the client", func(t *testing.T) {
		hang := makeTgz(t,
			tarEntry{Name: "apps/hang/go.mod", Body: []byte("module hang\n\ngo 1.24\n")},
			tarEntry{Name: "apps/hang/main.go", Body: []byte("package main\n\nfunc main() {\n\tfor {\n\t}\n}\n")},
		)

		// The client's deadline is far away: the flight's own timeout must fire first and be reported.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		start := time.Now()
		_, err := generateCtx(
			ctx,
			conn,
			&cmppb.ManifestRequestMetadata{
				AppRelPath: "apps/hang",
				Checksum:   checksum(hang),
				Env: appEnv(params(t,
					map[string]any{"name": "build", "string": "true"},
					map[string]any{"name": "timeout", "string": "500ms"},
				)),
			},
			hang,
			64<<10,
		)
		require.Error(t, err)
		require.Less(t, time.Since(start), 20*time.Second)
		require.ErrorContains(t, err, "failed to execute flight wasm")
	})

	t.Run("deadline leaves room for a structured error", func(t *testing.T) {
		hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		defer hang.Close()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		_, err := generateCtx(
			ctx,
			conn,
			&cmppb.ManifestRequestMetadata{
				AppRelPath: "apps/demo",
				Checksum:   checksum(repo), // repo-server always sends one, which makes the server drain the stream
				Env:        appEnv(params(t, map[string]any{"name": "wasm", "string": hang.URL + "/flight.wasm"})),
			},
			repo,
			64<<10,
		)

		// The server's own error arrives (with the deadline code), not the client-side deadline.
		require.Equal(t, connect.CodeDeadlineExceeded, connect.CodeOf(err), err)
		require.ErrorContains(t, err, "failed to execute flight wasm: failed to load remote wasm")
	})
}
