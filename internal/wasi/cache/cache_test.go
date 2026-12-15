package cache

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/internal"
)

// testWasm returns a minimal valid wasm module made unique by a custom section name.
func testWasm(name string) []byte {
	wasm := []byte("\x00asm\x01\x00\x00\x00")
	section := append(append([]byte{byte(len(name))}, name...), 0x00) // name + 1 byte payload
	return append(append(wasm, 0x00, byte(len(section))), section...)
}

func TestFromURLChecksAllowListAndChecksumOnCacheHit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testWasm("a"))
	}))
	defer server.Close()

	cache := NewModuleCache(t.TempDir(), internal.Globs{server.URL}, nil)

	sha := internal.SHA256HexString(testWasm("a"))

	mod, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.NoError(t, err)

	hit, err := cache.FromURL(t.Context(), FromURLParams{URL: server.URL, Checksum: strings.ToUpper(sha)})
	require.NoError(t, err)
	require.Same(t, mod, hit)

	_, err = cache.FromURL(t.Context(), FromURLParams{URL: server.URL, Checksum: strings.Repeat("0", 64)})
	require.ErrorContains(t, err, "failed to validate checksum")

	cache.AllowList = internal.Globs{"https://elsewhere/*"}
	_, err = cache.FromURL(t.Context(), FromURLParams{URL: server.URL})
	require.True(t, IsDisallowedModuleError(err), "allow-list must be enforced before cache hits: %v", err)
}
