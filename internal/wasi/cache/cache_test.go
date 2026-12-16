package cache

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/internal"
)

// testWasm returns a minimal valid wasm module made unique by a custom section name.
func testWasm(name string) []byte {
	wasm := []byte("\x00asm\x01\x00\x00\x00")
	section := append(append([]byte{byte(len(name))}, name...), 0x00) // name + 1 byte payload
	return append(append(wasm, 0x00, byte(len(section))), section...)
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(data)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	return buf.Bytes()
}

func TestFromURLDiskHitDoesNotRewrite(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	dir := t.TempDir()

	fetch := func() {
		cache := NewModuleCache(dir, nil, nil)
		_, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
		require.NoError(t, err)
	}

	fetch()
	require.EqualValues(t, 1, requests.Load())

	path := NewModuleCache(dir, nil, nil).fsPath(server.URL)
	before, err := os.Stat(path)
	require.NoError(t, err)

	time.Sleep(20 * time.Millisecond) // ensure a rewrite would produce a different mtime

	fetch() // fresh in-memory cache: must be served from disk
	require.EqualValues(t, 1, requests.Load(), "expected disk hit")

	after, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, before.ModTime(), after.ModTime(), "cache file was rewritten")

	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, file := range files {
		require.NotContains(t, file.Name(), ".tmp-", "leftover temp file")
	}
}

func TestDiskCacheCorruptFileRefetches(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	dir := t.TempDir()
	cache := NewModuleCache(dir, nil, nil)
	require.NoError(t, os.WriteFile(cache.fsPath(server.URL), []byte("not-gzip"), 0o600))

	mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)
	require.NotNil(t, mod)
	require.EqualValues(t, 1, requests.Load())

	// Disk file should now be healed and serve a fresh cache without hitting the network.
	cache2 := NewModuleCache(dir, nil, nil)
	mod2, err := cache2.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)
	require.NotNil(t, mod2)
	require.EqualValues(t, 1, requests.Load(), "healed disk cache should avoid network refetch")
}

func TestGunzipSizeLimit(t *testing.T) {
	defer func(limit int) { internal.MaxWasmSize = limit }(internal.MaxWasmSize)
	internal.MaxWasmSize = 1 << 10

	_, err := gunzip(gzipped(t, make([]byte, 1<<20)))
	require.ErrorContains(t, err, "exceeds")
}
