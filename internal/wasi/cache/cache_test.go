package cache

import (
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/wasi"
)

// testWasm returns a minimal valid wasm module made unique by a custom section name.
func testWasm(name string) []byte {
	wasm := []byte("\x00asm\x01\x00\x00\x00")
	section := append(append([]byte{byte(len(name))}, name...), 0x00) // name + 1 byte payload
	return append(append(wasm, 0x00, byte(len(section))), section...)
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
		cache := NewModuleCache(0, dir, nil, nil)
		_, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
		require.NoError(t, err)
	}

	fetch()
	require.EqualValues(t, 1, requests.Load())

	path := NewModuleCache(0, dir, nil, nil).fsPath(server.URL)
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
	cache := NewModuleCache(0, dir, nil, nil)
	require.NoError(t, os.WriteFile(cache.fsPath(server.URL), []byte("not-gzip"), 0o600))

	mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)
	require.NotNil(t, mod)
	require.EqualValues(t, 1, requests.Load())

	// Disk file should now be healed and serve a fresh cache without hitting the network.
	cache2 := NewModuleCache(0, dir, nil, nil)
	mod2, err := cache2.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)
	require.NotNil(t, mod2)
	require.EqualValues(t, 1, requests.Load(), "healed disk cache should avoid network refetch")
}

func TestFromURLChecksAllowListAndChecksumOnCacheHit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	cache := NewModuleCache(0, t.TempDir(), internal.Globs{server.URL}, nil)

	sha := internal.SHA256HexString(testWasm("a"))

	mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)

	hit, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL, Checksum: strings.ToUpper(sha)})
	require.NoError(t, err)
	require.Same(t, mod, hit)

	_, err = cache.FromURL(t.Context(), FromURLParams{URL: server.URL, Checksum: strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "failed to verify checksum")

	cache.allowList = internal.Globs{"https://elsewhere/*"}
	_, err = cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.True(t, IsDisallowedModuleError(err), "allow-list must be enforced before cache hits: %v", err)
}

func TestFromURLBadChecksumIsNotCached(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	cache := NewModuleCache(0, t.TempDir(), nil, nil)

	_, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL, Checksum: strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "failed to verify checksum")
	require.EqualValues(t, 1, requests.Load())

	_, err = os.Stat(cache.fsPath(server.URL))
	require.ErrorIs(t, err, os.ErrNotExist, "rejected module must not be persisted to disk")

	// A following caller without a pin must not be served the rejected bytes from memory or disk.
	mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)
	require.NotNil(t, mod)
	require.EqualValues(t, 2, requests.Load(), "rejected module must not be served from cache")
}

func TestFromURLRejectsConflictingChecksums(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	sha := internal.SHA256HexString(testWasm("a"))
	url := server.URL + "/module_sha256_" + sha + ".wasm"

	// Disallowed URLs report the allow-list error even when the checksums also conflict.
	restricted := NewModuleCache(0, t.TempDir(), internal.Globs{"https://elsewhere/*"}, nil)
	_, err := restricted.FromURL(t.Context(), FromURLParams{URL: url, Checksum: strings.Repeat("0", 64)})
	require.True(t, IsDisallowedModuleError(err), "allow-list error must take precedence: %v", err)

	cache := NewModuleCache(0, t.TempDir(), nil, nil)

	_, err = cache.FromURL(t.Context(), FromURLParams{URL: url, Checksum: strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "does not match the url checksum")
	require.EqualValues(t, 0, requests.Load(), "conflict must be rejected before fetching")

	// Matching (case-insensitive) explicit and url checksums are accepted.
	_, err = cache.FromURL(t.Context(), FromURLParams{URL: url, Checksum: strings.ToUpper(sha)})
	require.NoError(t, err)
}

func TestMaxMemoryVariantsCoexist(t *testing.T) {
	wasm := testWasm("a")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(wasm) }))
	defer srv.Close()

	for name, get := range map[string]func(*ModuleCache, uint32) (*wasi.Module, error){
		"FromSource": func(cache *ModuleCache, mem uint32) (*wasi.Module, error) {
			return cache.FromSource(t.Context(), wasm, ModuleAttrs{MaxMemoryMib: mem})
		},
		"FromURL": func(cache *ModuleCache, mem uint32) (*wasi.Module, error) {
			return cache.FromURL(t.Context(), FromURLParams{URL: srv.URL, Attrs: ModuleAttrs{MaxMemoryMib: mem}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache := NewModuleCache(0, t.TempDir(), nil, nil)

			small, err := get(cache, 16)
			require.NoError(t, err)
			large, err := get(cache, 32)
			require.NoError(t, err)

			require.NotSame(t, small, large)
			require.EqualValues(t, 16, small.MaxMemoryMib())
			require.EqualValues(t, 32, large.MaxMemoryMib())

			for range 2 {
				hit, err := get(cache, 16)
				require.NoError(t, err)
				require.Same(t, small, hit)

				hit, err = get(cache, 32)
				require.NoError(t, err)
				require.Same(t, large, hit)
			}
		})
	}
}

// collected reports whether ptr was garbage collected after a few GC cycles.
func collected[T any](ptr weak.Pointer[T]) bool {
	for range 5 {
		runtime.GC()
		if ptr.Value() == nil {
			return true
		}
	}
	return false
}

func TestFromSourcePinsInLRU(t *testing.T) {
	cache := NewModuleCache(1, t.TempDir(), nil, nil)

	ptr := func() weak.Pointer[wasi.Module] {
		mod, err := cache.FromSource(t.Context(), testWasm("a"), ModuleAttrs{})
		require.NoError(t, err)
		return weak.Make(mod)
	}()

	require.False(t, collected(ptr), "lru must keep FromSource modules alive across GC")

	hit, err := cache.FromSource(t.Context(), testWasm("a"), ModuleAttrs{})
	require.NoError(t, err)
	require.Same(t, ptr.Value(), hit)
}

func TestFromURLUsesOneLRUSlot(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testWasm(r.URL.Path))
	}))
	defer server.Close()

	const capacity = 3
	cache := NewModuleCache(capacity, t.TempDir(), nil, nil)

	var ptrs []weak.Pointer[wasi.Module]
	for i := range capacity {
		ptrs = append(ptrs, func() weak.Pointer[wasi.Module] {
			mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL + "/" + string(rune('a'+i))})
			require.NoError(t, err)
			return weak.Make(mod)
		}())
	}

	require.Equal(t, capacity, cache.lru.Length())
	for i, ptr := range ptrs {
		require.False(t, collected(ptr), "module %d evicted: FromURL must occupy a single lru slot", i)
	}
	runtime.KeepAlive(cache)
}

func TestWeakPoolHitPromotesToLRU(t *testing.T) {
	cache := NewModuleCache(1, t.TempDir(), nil, nil)

	ptr := func() weak.Pointer[wasi.Module] {
		mod, err := cache.FromSource(t.Context(), testWasm("a"), ModuleAttrs{})
		require.NoError(t, err)

		// Evict a from the lru into the weak pool while still holding it.
		_, err = cache.FromSource(t.Context(), testWasm("b"), ModuleAttrs{})
		require.NoError(t, err)

		hit, err := cache.FromSource(t.Context(), testWasm("a"), ModuleAttrs{})
		require.NoError(t, err)
		require.Same(t, mod, hit)

		return weak.Make(mod)
	}()

	require.False(t, collected(ptr), "weak pool hit must promote the module back into the lru")
	runtime.KeepAlive(cache)
}
