package cmp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/require"

	cmppb "github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin"
	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin/pluginconnect"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasi/host"
)

type tarEntry struct {
	Name     string
	Body     []byte
	Typeflag byte
	Linkname string
}

func makeTgz(t testing.TB, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		header := &tar.Header{Name: e.Name, Mode: 0o644, Size: int64(len(e.Body)), Typeflag: e.Typeflag, Linkname: e.Linkname}
		if header.Typeflag == 0 {
			header.Typeflag = tar.TypeReg
		}
		if header.Typeflag != tar.TypeReg {
			header.Size = 0
		}
		require.NoError(t, tw.WriteHeader(header))
		if header.Typeflag == tar.TypeReg {
			_, err := tw.Write(e.Body)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// padding returns n bytes of incompressible data to push streams well past the 128 KiB HTTP/2 window.
func padding(n int) []byte {
	data := make([]byte, n)
	_, _ = rand.NewChaCha8([32]byte{}).Read(data)
	return data
}

func params(t testing.TB, ps ...map[string]any) string {
	t.Helper()
	data, err := json.Marshal(ps)
	require.NoError(t, err)
	return string(data)
}

func appEnv(parameters string) []*cmppb.EnvEntry {
	return []*cmppb.EnvEntry{
		{Name: "ARGOCD_APP_NAME", Value: "test"},
		{Name: "ARGOCD_APP_NAMESPACE", Value: "foo"},
		{Name: "ARGOCD_APP_PARAMETERS", Value: parameters},
	}
}

// startServer serves svc on a fresh unix socket and returns a connected client.
func startServer(t testing.TB, svc *Service) pluginconnect.ConfigManagementPluginServiceClient {
	t.Helper()

	if svc == nil {
		svc = &Service{}
	}
	if svc.ModuleCache == nil {
		svc.ModuleCache = cache.NewModuleCache(0, t.TempDir(), nil, nil)
	}
	if svc.HostFuncs == nil {
		svc.HostFuncs = host.BuildFunctionMap(svc.Client)
	}
	if svc.Logger == nil {
		svc.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if svc.Namespace == "" {
		svc.Namespace = "argocd"
	}

	server := connect.NewServer()
	pluginconnect.RegisterConfigManagementPluginServiceHandler(server, svc)

	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(100<<20))

	return serve(t, mux)
}

// serve serves h over HTTP/2 on a fresh unix socket and returns a gRPC client connected to it.
func serve(t testing.TB, h http.Handler) pluginconnect.ConfigManagementPluginServiceClient {
	t.Helper()

	// unix socket paths are limited to ~108 bytes, so avoid t.TempDir's long names.
	dir, err := os.MkdirTemp("", "cmp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "yokecd.sock")

	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	server := http.Server{
		Addr:    socket,
		Handler: h,
		Protocols: func() *http.Protocols {
			protos := new(http.Protocols)
			protos.SetHTTP1(true)
			protos.SetUnencryptedHTTP2(true)
			return protos
		}(),
	}

	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
		Protocols: func() *http.Protocols {
			protocols := new(http.Protocols)
			protocols.SetUnencryptedHTTP2(true)
			return protocols
		}(),
	}

	t.Cleanup(transport.CloseIdleConnections)

	// Like repo-server: gRPC protocol, 100 MiB messages.
	return pluginconnect.NewConfigManagementPluginServiceClient(connect.NewClient(connecthttp.NewTransport(
		&http.Client{Transport: transport},
		"http://cmp",
		connecthttp.WithGRPC(),
	)))
}

// repoUpload is the client side of a client-streaming RPC: *GenerateManifestClientStream and its siblings.
type repoUpload[Res any] interface {
	Send(*cmppb.AppStreamRequest) error
	CloseAndReceive() (*Res, error)
}

// sendRepo performs a client-streaming RPC the way repo-server does: metadata, all chunks, then CloseAndReceive.
// Like repo-server (util/cmp/stream.go sendFile), a failed send is returned as-is, hiding the server's status.
func sendRepo[Res any](stream repoUpload[Res], err error, md *cmppb.ManifestRequestMetadata, repo []byte, chunkSize int) (*Res, error) {
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&cmppb.AppStreamRequest{Request: &cmppb.AppStreamRequest_Metadata{Metadata: md}}); err != nil {
		return nil, fmt.Errorf("error sending metadata: %w", err)
	}
	for len(repo) > 0 {
		n := min(chunkSize, len(repo))
		chunk := &cmppb.File{Chunk: repo[:n]}
		if err := stream.Send(&cmppb.AppStreamRequest{Request: &cmppb.AppStreamRequest_File{File: chunk}}); err != nil {
			return nil, fmt.Errorf("error sending file: %w", err)
		}
		repo = repo[n:]
	}
	return stream.CloseAndReceive()
}

func generateCtx(ctx context.Context, client pluginconnect.ConfigManagementPluginServiceClient, md *cmppb.ManifestRequestMetadata, repo []byte, chunkSize int) (*cmppb.ManifestResponse, error) {
	stream, err := client.GenerateManifest(ctx)
	return sendRepo(stream, err, md, repo, chunkSize)
}

func generate(t testing.TB, client pluginconnect.ConfigManagementPluginServiceClient, md *cmppb.ManifestRequestMetadata, repo []byte, chunkSize int) (*cmppb.ManifestResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return generateCtx(ctx, client, md, repo, chunkSize)
}

func TestScanFiles(t *testing.T) {
	repo := makeTgz(t,
		tarEntry{Name: "apps/", Typeflag: tar.TypeDir},
		tarEntry{Name: "apps/demo/other.yaml", Body: []byte("other")},
		tarEntry{Name: "./apps/demo/values.yaml", Body: []byte("foo: bar")},
		tarEntry{Name: "apps/demo/link.yaml", Typeflag: tar.TypeSymlink, Linkname: "values.yaml"},
		tarEntry{Name: "../apps/demo/escape.yaml", Body: []byte("evil")},
		tarEntry{Name: "zzz/after.yaml", Body: []byte("after")},
	)

	files, err := scanFiles(bytes.NewReader(repo), []string{
		"apps/demo/values.yaml",
		"apps/demo/link.yaml",
	})
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{"apps/demo/values.yaml": []byte("foo: bar")}, files, "symlinks and unrelated files are ignored")

	files, err = scanFiles(bytes.NewReader(makeTgz(t, tarEntry{Name: "a", Body: []byte("a")})), []string{"b"})
	require.NoError(t, err)
	require.Empty(t, files)

	// "../apps/demo/escape.yaml" stays outside the root after cleaning, so it can never match a wanted path.
	files, err = scanFiles(bytes.NewReader(repo), []string{"apps/demo/escape.yaml"})
	require.NoError(t, err)
	require.Empty(t, files)

	_, err = scanFiles(bytes.NewReader([]byte("not gzip")), []string{"a"})
	require.ErrorContains(t, err, "gzip")
}

func TestUntarStaysInRoot(t *testing.T) {
	parent := t.TempDir()
	dst := filepath.Join(parent, "repo")
	require.NoError(t, os.Mkdir(dst, 0o755))

	repo := makeTgz(t,
		tarEntry{Name: "apps/demo/main.go", Body: []byte("package main")},
		tarEntry{Name: "apps/demo/link.go", Typeflag: tar.TypeSymlink, Linkname: "main.go"},
		tarEntry{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "/etc"},
	)
	require.NoError(t, untar(bytes.NewReader(repo), dst))

	data, err := os.ReadFile(filepath.Join(dst, "apps/demo/main.go"))
	require.NoError(t, err)
	require.Equal(t, "package main", string(data))

	for _, name := range []string{"apps/demo/link.go", "escape"} {
		_, err := os.Lstat(filepath.Join(dst, name))
		require.ErrorIs(t, err, os.ErrNotExist, "symlinks are not extracted: %s", name)
	}

	for _, name := range []string{"../escape.txt", "a/../../escape.txt"} {
		err := untar(bytes.NewReader(makeTgz(t, tarEntry{Name: name, Body: []byte("evil")})), dst)
		require.Error(t, err, name)
		_, err = os.Stat(filepath.Join(parent, "escape.txt"))
		require.ErrorIs(t, err, os.ErrNotExist, name)
	}
}

func TestGenerateManifestStreamHandling(t *testing.T) {
	conn := startServer(t, nil)

	big := makeTgz(t,
		tarEntry{Name: "apps/demo/values.yaml", Body: []byte("foo: {hello: world}")},
		tarEntry{Name: "apps/demo/blob.bin", Body: padding(4 << 20)},
	)
	require.Greater(t, len(big), 1<<20)

	unreachableWasm := map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"}

	t.Run("early config error past 128KiB still drains", func(t *testing.T) {
		for _, chunkSize := range []int{1024, 256 << 10} {
			_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
				AppRelPath: "apps/demo",
				Checksum:   checksum(big),
				Env:        appEnv(params(t, map[string]any{"name": "args", "array": []string{"x"}})),
			}, big, chunkSize)
			require.ErrorContains(t, err, "wasm parameter must be provided or build enabled")
		}
	})

	t.Run("missing metadata", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{AppRelPath: "apps/demo"}, big, 1024)
		require.ErrorContains(t, err, "ARGOCD_APP_NAME")
	})

	t.Run("absolute app path", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "/etc",
			Env:        appEnv(params(t, unreachableWasm)),
		}, big, 1024)
		require.ErrorContains(t, err, "cannot be absolute")
	})

	t.Run("input files outside of the repository are not found", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				unreachableWasm,
				map[string]any{"name": "inputFiles", "array": []string{"../../../etc/passwd"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "could not read file '../../../etc/passwd'")
	})

	t.Run("missing input file", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				unreachableWasm,
				map[string]any{"name": "inputFiles", "array": []string{"nope.yaml"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "could not read file 'nope.yaml'")
	})

	t.Run("symlinked input files are not resolved", func(t *testing.T) {
		linked := makeTgz(t,
			tarEntry{Name: "apps/demo/values.yaml", Typeflag: tar.TypeSymlink, Linkname: "../../shared/values.yaml"},
			tarEntry{Name: "shared/values.yaml", Body: []byte("foo: {hello: world}")},
		)
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(linked),
			Env: appEnv(params(t,
				unreachableWasm,
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, linked, 1024)
		require.ErrorContains(t, err, "could not read file 'values.yaml'")
	})

	t.Run("checksum mismatch", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   strings.Repeat("0", 64),
			Env: appEnv(params(t,
				unreachableWasm,
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "checksum")
	})

	t.Run("input files are read before the remote fetch", func(t *testing.T) {
		_, err := generate(t, conn, &cmppb.ManifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				unreachableWasm,
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, big, 1024)
		// Getting as far as the module fetch means the scan, drain and checksum all succeeded.
		require.ErrorContains(t, err, "failed to execute flight wasm")
	})
}
