package cache

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/internal/wasi"
)

// testWasm returns a minimal valid wasm module made unique by a custom section name.
func testWasm(name string) []byte {
	wasm := []byte("\x00asm\x01\x00\x00\x00")
	section := append(append([]byte{byte(len(name))}, name...), 0x00) // name + 1 byte payload
	return append(append(wasm, 0x00, byte(len(section))), section...)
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
			cache := NewModuleCache(t.TempDir(), nil, nil)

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
