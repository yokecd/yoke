package cmp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yokecd/yoke/cmd/yokecd/internal/svr"
	"github.com/yokecd/yoke/internal/k8s"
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

func appEnv(parameters string) []envEntry {
	return []envEntry{
		{Name: "ARGOCD_APP_NAME", Value: "test"},
		{Name: "ARGOCD_APP_NAMESPACE", Value: "foo"},
		{Name: "ARGOCD_APP_PARAMETERS", Value: parameters},
	}
}

// startServer serves svc on a fresh unix socket and returns a connected client.
func startServer(t testing.TB, svc *service) *grpc.ClientConn {
	t.Helper()

	if svc == nil {
		svc = &service{}
	}
	if svc.mods == nil {
		svc.mods = cache.NewModuleCache(t.TempDir(), nil, nil)
	}
	if svc.hostFuncs == nil {
		svc.hostFuncs = host.BuildFunctionMap(svc.client)
	}
	if svc.logger == nil {
		svc.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if svc.namespace == "" {
		svc.namespace = "argocd"
	}

	// unix socket paths are limited to ~108 bytes, so avoid t.TempDir's long names.
	dir, err := os.MkdirTemp("", "cmp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "yokecd.sock")

	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)

	server := newGRPCServer(svc)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(
		"unix://"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodecV2(codec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// call performs a client-streaming RPC the way repo-server does: metadata, all chunks, then CloseAndRecv.
// Like repo-server (util/cmp/stream.go sendFile), a failed send is returned as-is, hiding the server's status.
func call(ctx context.Context, conn *grpc.ClientConn, method string, md *manifestRequestMetadata, repo []byte, chunkSize int, resp message) error {
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ClientStreams: true}, "/"+serviceName+"/"+method)
	if err != nil {
		return err
	}
	if err := stream.SendMsg(&appStreamRequest{Metadata: md}); err != nil {
		return fmt.Errorf("error sending metadata: %w", err)
	}
	for len(repo) > 0 {
		n := min(chunkSize, len(repo))
		if err := stream.SendMsg(&appStreamRequest{File: &file{Chunk: repo[:n]}}); err != nil {
			return fmt.Errorf("error sending file: %w", err)
		}
		repo = repo[n:]
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	return stream.RecvMsg(resp)
}

func generate(t testing.TB, conn *grpc.ClientConn, md *manifestRequestMetadata, repo []byte, chunkSize int) (*manifestResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var resp manifestResponse
	return &resp, call(ctx, conn, "GenerateManifest", md, repo, chunkSize, &resp)
}

func TestRepoPath(t *testing.T) {
	for _, tc := range []struct {
		App, Name, Expected, Error string
	}{
		{App: ".", Name: "values.yaml", Expected: "values.yaml"},
		{App: "apps/demo", Name: "values.yaml", Expected: "apps/demo/values.yaml"},
		{App: "apps/demo", Name: "./sub/../values.yaml", Expected: "apps/demo/values.yaml"},
		{App: "apps/demo", Name: "../shared/values.yaml", Expected: "apps/shared/values.yaml"},
		{App: "apps/demo", Name: "../../../etc/passwd", Error: "escapes the repository"},
		{App: ".", Name: "../x", Error: "escapes the repository"},
		{App: "apps", Name: "/etc/passwd", Error: "must be relative"},
		{App: "../outside", Name: "values.yaml", Error: "must be relative"},
	} {
		actual, err := repoPath(tc.App, tc.Name)
		if tc.Error != "" {
			require.ErrorContains(t, err, tc.Error, "%s + %s", tc.App, tc.Name)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.Expected, actual)
	}
}

func TestScanFiles(t *testing.T) {
	repo := makeTgz(t,
		tarEntry{Name: "apps/", Typeflag: tar.TypeDir},
		tarEntry{Name: "apps/demo/other.yaml", Body: []byte("other")},
		tarEntry{Name: "./apps/demo/values.yaml", Body: []byte("foo: bar")},
		tarEntry{Name: "apps/demo/link.yaml", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		tarEntry{Name: "../apps/demo/escape.yaml", Body: []byte("evil")},
		tarEntry{Name: "apps/demo/big.bin", Body: padding(2048)},
		tarEntry{Name: "zzz/after.yaml", Body: []byte("never read")},
	)

	files, sawSymlink, err := scanFiles(bytes.NewReader(repo), map[string]int64{
		"apps/demo/values.yaml": 1024,
		"apps/demo/link.yaml":   1024,
	})
	require.NoError(t, err)
	require.Equal(t, map[string][]byte{"apps/demo/values.yaml": []byte("foo: bar")}, files, "symlinks and unrelated files are ignored")
	require.True(t, sawSymlink)

	_, sawSymlink, err = scanFiles(bytes.NewReader(makeTgz(t, tarEntry{Name: "a", Body: []byte("a")})), map[string]int64{"b": 1024})
	require.NoError(t, err)
	require.False(t, sawSymlink)

	// "../apps/demo/escape.yaml" stays outside the root after cleaning, so it can never match a wanted path.
	files, _, err = scanFiles(bytes.NewReader(repo), map[string]int64{"apps/demo/escape.yaml": 1024})
	require.NoError(t, err)
	require.Empty(t, files)

	_, _, err = scanFiles(bytes.NewReader(repo), map[string]int64{"apps/demo/big.bin": 1024})
	require.ErrorContains(t, err, "exceeds")
}

func TestUntarStaysInRoot(t *testing.T) {
	parent := t.TempDir()
	dst := filepath.Join(parent, "repo")
	require.NoError(t, os.Mkdir(dst, 0o755))

	repo := makeTgz(t,
		tarEntry{Name: "apps/demo/link.go", Typeflag: tar.TypeSymlink, Linkname: "main.go"}, // before its target
		tarEntry{Name: "apps/demo/main.go", Body: []byte("package main")},
		tarEntry{Name: "apps/other", Typeflag: tar.TypeSymlink, Linkname: "demo"},
		tarEntry{Name: "apps/dangling", Typeflag: tar.TypeSymlink, Linkname: "nope"},
	)
	require.NoError(t, untar(bytes.NewReader(repo), dst))

	for _, name := range []string{"apps/demo/main.go", "apps/demo/link.go", "apps/other/main.go"} {
		data, err := os.ReadFile(filepath.Join(dst, name))
		require.NoError(t, err, name)
		require.Equal(t, "package main", string(data), name)
	}

	for name, entries := range map[string][]tarEntry{
		"relative":             {{Name: "apps/demo/link", Typeflag: tar.TypeSymlink, Linkname: "../../../../etc"}},
		"absolute":             {{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc"}},
		"through another link": {{Name: "b", Typeflag: tar.TypeSymlink, Linkname: "."}, {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "b/../escape.txt"}},
	} {
		err := untar(bytes.NewReader(makeTgz(t, entries...)), t.TempDir())
		require.ErrorContains(t, err, "illegal symlink", name)
	}

	for _, name := range []string{"../escape.txt", "a/../../escape.txt"} {
		err := untar(bytes.NewReader(makeTgz(t, tarEntry{Name: name, Body: []byte("evil")})), dst)
		require.ErrorContains(t, err, "escapes", name)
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

	t.Run("discard mode never gunzips", func(t *testing.T) {
		// Not a gzip stream at all: only a mode that doesn't decompress gets to the (failing) module fetch.
		garbage := padding(1 << 20)
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(garbage),
			Env:        appEnv(params(t, map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"})),
		}, garbage, 1024)
		require.ErrorContains(t, err, "failed to execute flight wasm")
		require.NotContains(t, err.Error(), "gzip")
	})

	t.Run("early config error past 128KiB still drains", func(t *testing.T) {
		for _, chunkSize := range []int{1024, 256 << 10} {
			_, err := generate(t, conn, &manifestRequestMetadata{
				AppRelPath: "apps/demo",
				Checksum:   checksum(big),
				Env:        appEnv(params(t, map[string]any{"name": "args", "array": []string{"x"}})),
			}, big, chunkSize)
			require.ErrorContains(t, err, "wasm parameter must be provided or build enabled")
		}
	})

	t.Run("missing metadata", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{AppRelPath: "apps/demo"}, big, 1024)
		require.ErrorContains(t, err, "ARGOCD_APP_NAME")
	})

	t.Run("path traversal in inputFiles", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"},
				map[string]any{"name": "inputFiles", "array": []string{"../../../etc/passwd"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "escapes the repository")
	})

	t.Run("missing input file", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"},
				map[string]any{"name": "inputFiles", "array": []string{"nope.yaml"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "could not read file 'nope.yaml'")
	})

	t.Run("symlinked input files resolve", func(t *testing.T) {
		linked := makeTgz(t,
			tarEntry{Name: "apps/demo/values.yaml", Typeflag: tar.TypeSymlink, Linkname: "../../shared/values.yaml"},
			tarEntry{Name: "apps/demo/conf", Typeflag: tar.TypeSymlink, Linkname: "../../shared"},
			tarEntry{Name: "shared/values.yaml", Body: []byte("foo: {hello: world}")},
		)
		for _, input := range []string{"values.yaml", "conf/values.yaml"} {
			_, err := generate(t, conn, &manifestRequestMetadata{
				AppRelPath: "apps/demo",
				Checksum:   checksum(linked),
				Env: appEnv(params(t,
					map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"},
					map[string]any{"name": "inputFiles", "array": []string{input}},
				)),
			}, linked, 1024)
			// Getting as far as the module fetch means the symlinked file was read.
			require.ErrorContains(t, err, "failed to execute flight wasm", input)
		}
	})

	t.Run("checksum mismatch", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   strings.Repeat("0", 64),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"},
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, big, 1024)
		require.ErrorContains(t, err, "checksum mismatch")
	})

	t.Run("input files are read before the remote fetch", func(t *testing.T) {
		_, err := generate(t, conn, &manifestRequestMetadata{
			AppRelPath: "apps/demo",
			Checksum:   checksum(big),
			Env: appEnv(params(t,
				map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"},
				map[string]any{"name": "inputFiles", "array": []string{"values.yaml"}},
			)),
		}, big, 1024)
		// Getting as far as the module fetch means the scan, drain and checksum all succeeded.
		require.ErrorContains(t, err, "failed to execute flight wasm")
	})
}

type panicHandler struct{ slog.Handler }

func (panicHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (panicHandler) Handle(context.Context, slog.Record) error { panic("boom") }

// syncBuffer is a bytes.Buffer safe to write from the server while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPanicReleasesSlot(t *testing.T) {
	var panicked atomic.Bool
	defer func(orig func(context.Context, *cache.ModuleCache, *k8s.Client, map[string]any, svr.ExecuteReq) ([]byte, error)) {
		eval = orig
	}(eval)
	eval = func(context.Context, *cache.ModuleCache, *k8s.Client, map[string]any, svr.ExecuteReq) ([]byte, error) {
		if !panicked.Swap(true) {
			panic("eval boom")
		}
		return nil, errors.New("eval ok")
	}

	var logs syncBuffer
	conn := startServer(t, &service{limiter: svr.NewLimiter(1), logger: slog.New(slog.NewTextHandler(&logs, nil))})

	repo := makeTgz(t, tarEntry{Name: "apps/demo/values.yaml", Body: []byte("{}")})
	md := &manifestRequestMetadata{
		AppRelPath: "apps/demo",
		Checksum:   checksum(repo),
		Env:        appEnv(params(t, map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"})),
	}

	_, err := generate(t, conn, md, repo, 1024)
	require.Equal(t, codes.Internal, status.Code(err), err)
	require.ErrorContains(t, err, "eval boom")
	require.Contains(t, logs.String(), "panic in grpc handler")
	require.Contains(t, logs.String(), "goroutine ", "stack trace is logged")

	// With the only slot leaked, this would block until the deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var resp manifestResponse
	err = call(ctx, conn, "GenerateManifest", md, repo, 1024, &resp)
	require.ErrorContains(t, err, "eval ok")
}

func TestHandlerPanicIsRecovered(t *testing.T) {
	// The request logger panics, standing in for any bug reachable from a request.
	conn := startServer(t, &service{logger: slog.New(panicHandler{slog.NewTextHandler(io.Discard, nil)})})

	repo := makeTgz(t, tarEntry{Name: "apps/demo/values.yaml", Body: []byte("{}")})
	md := &manifestRequestMetadata{
		AppRelPath: "apps/demo",
		Checksum:   checksum(repo),
		Env:        appEnv(params(t, map[string]any{"name": "args", "array": []string{"x"}})),
	}
	for range 2 { // the second call proves the server survived the first
		_, err := generate(t, conn, md, repo, 1024)
		require.Equal(t, codes.Internal, status.Code(err), err)
		require.ErrorContains(t, err, "boom")
	}
}

func TestSpool(t *testing.T) {
	defer func(limit int64) { spoolMemoryLimit = limit }(spoolMemoryLimit)
	spoolMemoryLimit = 1 << 10
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	data := padding(4 << 10)
	for _, size := range []int{512, 4 << 10} {
		var sp spool
		_, err := sp.Write(data[:size/2])
		require.NoError(t, err)
		_, err = sp.Write(data[size/2 : size])
		require.NoError(t, err)

		spilled, err := os.ReadDir(tmp)
		require.NoError(t, err)
		require.Len(t, spilled, map[bool]int{false: 0, true: 1}[int64(size) > spoolMemoryLimit], size)

		r, err := sp.Reader()
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		require.Equal(t, data[:size], got, size)

		require.NoError(t, sp.Close())
		left, err := os.ReadDir(tmp)
		require.NoError(t, err)
		require.Empty(t, left, "spilled file must be removed")
	}
}

func TestGenerateManifestSpool(t *testing.T) {
	conn := startServer(t, nil)
	remoteWasm := map[string]any{"name": "wasm", "string": "http://127.0.0.1:1/flight.wasm"}
	inputs := func(names ...string) []envEntry {
		return appEnv(params(t, remoteWasm, map[string]any{"name": "inputFiles", "array": names}))
	}

	big := makeTgz(t,
		tarEntry{Name: "apps/demo/values.yaml", Body: []byte("foo: {hello: world}")},
		tarEntry{Name: "apps/demo/blob.bin", Body: padding(4 << 20)},
	)

	t.Run("no symlinks never touch disk", func(t *testing.T) {
		// Set after startServer: its socket must not land in a long temp path. Any temp file or dir now fails.
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

		_, err := generate(t, conn, &manifestRequestMetadata{AppRelPath: "apps/demo", Checksum: checksum(big), Env: inputs("values.yaml")}, big, 64<<10)
		require.ErrorContains(t, err, "failed to execute flight wasm")

		// A missing file in a repository without symlinks is reported as such, without extracting the repository.
		_, err = generate(t, conn, &manifestRequestMetadata{AppRelPath: "apps/demo", Checksum: checksum(big), Env: inputs("nope.yaml")}, big, 64<<10)
		require.ErrorContains(t, err, "could not read file 'nope.yaml'")
	})

	t.Run("symlinks resolve from a spilled spool", func(t *testing.T) {
		defer func(limit int64) { spoolMemoryLimit = limit }(spoolMemoryLimit)
		spoolMemoryLimit = 64 << 10
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)

		linked := makeTgz(t,
			tarEntry{Name: "apps/demo/values.yaml", Typeflag: tar.TypeSymlink, Linkname: "../../shared/values.yaml"},
			tarEntry{Name: "apps/demo/blob.bin", Body: padding(1 << 20)},
			tarEntry{Name: "shared/values.yaml", Body: []byte("foo: {hello: world}")},
		)
		_, err := generate(t, conn, &manifestRequestMetadata{AppRelPath: "apps/demo", Checksum: checksum(linked), Env: inputs("values.yaml")}, linked, 64<<10)
		require.ErrorContains(t, err, "failed to execute flight wasm")

		left, err := os.ReadDir(tmp)
		require.NoError(t, err)
		require.Empty(t, left, "spool file and extracted repository must be removed")
	})

	t.Run("scan error mid-stream still drains", func(t *testing.T) {
		// Spill so that a spool closed before the drain would fail it.
		defer func(limit int64) { spoolMemoryLimit = limit }(spoolMemoryLimit)
		spoolMemoryLimit = 1 << 10
		t.Setenv("TMPDIR", t.TempDir())

		repo := makeTgz(t,
			tarEntry{Name: "apps/demo/values.yaml", Body: make([]byte, maxInputFileSize+1)},
			tarEntry{Name: "apps/demo/blob.bin", Body: padding(512 << 10)},
		)
		for _, chunkSize := range []int{1024, 64 << 10} {
			_, err := generate(t, conn, &manifestRequestMetadata{AppRelPath: "apps/demo", Checksum: checksum(repo), Env: inputs("values.yaml")}, repo, chunkSize)
			require.ErrorContains(t, err, "exceeds", "a stalled or aborted stream hides the server's error")
		}
	})
}
