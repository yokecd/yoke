package cache

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"weak"

	"github.com/davidmdm/x/xsync"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/wasi"
	"github.com/yokecd/yoke/internal/xcrypto"
	"github.com/yokecd/yoke/pkg/yoke"
)

type moduleKey struct {
	id           string
	maxMemoryMib uint32
}

type urlFlightKey struct {
	url          string
	checksum     string
	insecure     bool
	maxMemoryMib uint32
}

type ModuleAttrs struct {
	MaxMemoryMib    uint32
	HostFunctionMap map[string]any
}

type loadResult struct {
	wasm     []byte
	fromDisk bool
}

type ModuleCache struct {
	lru  *LRU[moduleKey, *wasi.Module]
	mods *xsync.Map[moduleKey, weak.Pointer[wasi.Module]]
	shas *xsync.Map[string, string]

	loads    *singleFlightGroup[string, loadResult]
	writes   *singleFlightGroup[string, struct{}]
	compiles *singleFlightGroup[moduleKey, *wasi.Module]
	modules  *singleFlightGroup[urlFlightKey, *wasi.Module]

	fsRoot    string
	allowList internal.Globs
	keys      xcrypto.PublicKeySet
}

func NewModuleCache(lruCapacity int, fsRoot string, globs internal.Globs, keys xcrypto.PublicKeySet) *ModuleCache {
	return &ModuleCache{
		lru:       MakeLRU[moduleKey, *wasi.Module](lruCapacity),
		mods:      new(xsync.Map[moduleKey, weak.Pointer[wasi.Module]]),
		shas:      new(xsync.Map[string, string]),
		loads:     new(singleFlightGroup[string, loadResult]),
		compiles:  new(singleFlightGroup[moduleKey, *wasi.Module]),
		writes:    new(singleFlightGroup[string, struct{}]),
		modules:   new(singleFlightGroup[urlFlightKey, *wasi.Module]),
		fsRoot:    fsRoot,
		allowList: globs,
		keys:      keys,
	}
}

func (cache *ModuleCache) All() iter.Seq[*wasi.Module] {
	return func(yield func(*wasi.Module) bool) {
		seen := map[*wasi.Module]struct{}{}
		for _, ptr := range cache.mods.All() {
			if instance := ptr.Value(); instance != nil {
				if _, ok := seen[instance]; ok {
					continue
				}
				seen[instance] = struct{}{}
				if !yield(instance) {
					return
				}
			}
		}
	}
}

func (cache *ModuleCache) FromSource(ctx context.Context, wasm []byte, attrs ModuleAttrs) (*wasi.Module, error) {
	key := moduleKey{id: internal.SHA1HexString(wasm), maxMemoryMib: attrs.MaxMemoryMib}
	if mod := cache.pullFromCache(key); mod != nil {
		return mod, nil
	}

	mod, err := cache.fromSource(ctx, key, wasm, attrs)
	if err != nil {
		return nil, err
	}

	cache.lru.Insert(key, mod)

	return mod, nil
}

// fromSource compiles wasm into the weak pool under key without pinning it in the lru.
// Callers are responsible for inserting the module into the lru.
func (cache *ModuleCache) fromSource(ctx context.Context, modKey moduleKey, wasm []byte, attrs ModuleAttrs) (*wasi.Module, error) {
	return cache.compiles.Do(ctx, modKey, func(ctx context.Context, key moduleKey) (*wasi.Module, error) {
		if ptr, ok := cache.mods.Load(modKey); ok {
			if instance := ptr.Value(); instance != nil {
				return instance, nil
			}
		}
		instance, err := wasi.Compile(ctx, wasi.CompileParams{
			Wasm:            wasm,
			CacheDir:        cache.fsRoot,
			MaxMemoryMib:    attrs.MaxMemoryMib,
			HostFunctionMap: attrs.HostFunctionMap,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to compile module: %w", err)
		}

		cache.mods.Store(modKey, weak.Make(&instance))

		return &instance, nil
	})
}

type ErrDisallowedModule string

func (err ErrDisallowedModule) Error() string {
	return string(err)
}

func (ErrDisallowedModule) Is(err error) bool {
	_, ok := err.(ErrDisallowedModule)
	return ok
}

func IsDisallowedModuleError(err error) bool {
	return errors.Is(err, ErrDisallowedModule(""))
}

func (cache *ModuleCache) loadWasm(ctx context.Context, uri string, insecure bool) (result loadResult, err error) {
	if compressed, err := os.ReadFile(cache.fsPath(uri)); err == nil {
		if data, err := internal.Gunzip(bytes.NewReader(compressed)); err == nil {
			return loadResult{wasm: data, fromDisk: true}, nil
		}
	}

	data, err := yoke.LoadWasmFromURL(ctx, uri, insecure)
	if err != nil {
		return loadResult{}, fmt.Errorf("failed to load wasm: %w", err)
	}

	return loadResult{wasm: data, fromDisk: false}, nil
}

type FromURLParams struct {
	URL      string
	Checksum string
	Insecure bool
	Attrs    ModuleAttrs
}

func (cache *ModuleCache) ValidateURL(url string) error {
	if !cache.allowList.Match(url) {
		return ErrDisallowedModule(fmt.Sprintf("module %q not allowed", url))
	}
	return nil
}

func (cache *ModuleCache) FromURL(ctx context.Context, params FromURLParams) (mod *wasi.Module, err error) {
	if err := cache.ValidateURL(params.URL); err != nil {
		return nil, err
	}

	if urlChecksum := internal.ChecksumFromPath(params.URL); urlChecksum != "" && params.Checksum != "" && !strings.EqualFold(urlChecksum, params.Checksum) {
		return nil, fmt.Errorf("configured checksum validation does not match the url checksum: %s does not equal %s", params.Checksum, urlChecksum)
	}

	defer func() {
		if mod != nil {
			if expected := params.Checksum; expected != "" && !strings.EqualFold(expected, mod.SHA256Checksum()) {
				mod, err = nil, fmt.Errorf("failed to verify checksum for module: expected %q but got %q", expected, mod.SHA256Checksum())
			}
		}
	}()

	if sha1, ok := cache.shas.Load(params.URL); ok {
		if mod := cache.pullFromCache(moduleKey{id: sha1, maxMemoryMib: params.Attrs.MaxMemoryMib}); mod != nil {
			return mod, err
		}
	}

	flightKey := urlFlightKey{
		url:          params.URL,
		checksum:     params.Checksum,
		insecure:     params.Insecure,
		maxMemoryMib: params.Attrs.MaxMemoryMib,
	}
	return cache.modules.Do(ctx, flightKey, func(ctx context.Context, _ urlFlightKey) (*wasi.Module, error) {
		return cache.fromURL(ctx, params)
	})
}

func (cache *ModuleCache) fromURL(ctx context.Context, params FromURLParams) (*wasi.Module, error) {
	if sha1, ok := cache.shas.Load(params.URL); ok {
		if mod := cache.pullFromCache(moduleKey{id: sha1, maxMemoryMib: params.Attrs.MaxMemoryMib}); mod != nil {
			return mod, nil
		}
	}

	loadResult, err := cache.loads.Do(ctx, params.URL, func(ctx context.Context, url string) (loadResult, error) {
		return cache.loadWasm(ctx, url, params.Insecure)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load wasm from %q: %w", params.URL, err)
	}

	if len(cache.keys) > 0 && (len(cache.allowList) == 0 || !cache.allowList.Match(params.URL)) {
		if err := xcrypto.VerifyModule(cache.keys, loadResult.wasm); err != nil {
			return nil, fmt.Errorf("failed to verify module: %w", err)
		}
	}

	if expected := cmp.Or(params.Checksum, internal.ChecksumFromPath(params.URL)); expected != "" {
		if actual := internal.SHA256HexString(loadResult.wasm); !strings.EqualFold(expected, actual) {
			return nil, fmt.Errorf("failed to verify checksum for module: expected %q but got %q", expected, actual)
		}
	}

	if !loadResult.fromDisk {
		if _, err := cache.writes.Do(ctx, params.URL, func(ctx context.Context, url string) (struct{}, error) {
			return struct{}{}, cache.toDisk(url, loadResult.wasm)
		}); err != nil {
			return nil, fmt.Errorf("failed to cache module on disk: %w", err)
		}
	}

	modKey := moduleKey{id: internal.SHA1HexString(loadResult.wasm), maxMemoryMib: params.Attrs.MaxMemoryMib}

	module, err := cache.fromSource(ctx, modKey, loadResult.wasm, params.Attrs)
	if err != nil {
		return nil, err
	}

	cache.lru.Insert(modKey, module)
	cache.shas.Store(params.URL, modKey.id)

	return module, nil
}

func (cache *ModuleCache) fsPath(uri string) string {
	return filepath.Join(cache.fsRoot, internal.SHA1HexString([]byte(uri)))
}

// toDisk atomically writes the gzipped wasm to the fs cache so that readers never observe a partial file.
func (cache *ModuleCache) toDisk(url string, wasm []byte) error {
	dst := cache.fsPath(url)

	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()

	bw := bufio.NewWriterSize(tmp, 64<<10)
	gw := gzip.NewWriter(bw)

	if _, err := gw.Write(wasm); err != nil {
		return fmt.Errorf("failed to gzip wasm data: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("failed to close gzip writer: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("failed to flush gzip buffer: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary wasm cache destination: %w", err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("failed to move cache file into place: %w", err)
	}
	return nil
}

func (cache *ModuleCache) pullFromCache(key moduleKey) *wasi.Module {
	if mod, ok := cache.lru.Find(key); ok && mod != nil {
		return mod
	}
	if ptr, ok := cache.mods.Load(key); ok {
		if mod := ptr.Value(); mod != nil {
			cache.lru.Insert(key, mod) // promote weak pool hits back into the lru
			return mod
		}
	}
	return nil
}
