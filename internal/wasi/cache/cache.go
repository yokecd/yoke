package cache

import (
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
	"sync"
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

type CachedModule struct {
	Instance weak.Pointer[wasi.Module]
	mutex    sync.RWMutex
}

func (mod *CachedModule) Reference() *wasi.Module {
	mod.mutex.RLock()
	defer mod.mutex.RUnlock()
	return mod.Instance.Value()
}

type ModuleCache struct {
	lru   *LRU[moduleKey, *wasi.Module]
	mods  *xsync.Map[moduleKey, *CachedModule]
	locks *xsync.Map[string, *sync.Mutex]
	shas  *xsync.Map[string, string]

	fsRoot    string
	allowList internal.Globs
	keys      xcrypto.PublicKeySet
}

func NewModuleCache(lruCapacity int, fsRoot string, globs internal.Globs, keys xcrypto.PublicKeySet) *ModuleCache {
	return &ModuleCache{
		lru:       MakeLRU[moduleKey, *wasi.Module](lruCapacity),
		mods:      new(xsync.Map[moduleKey, *CachedModule]),
		locks:     new(xsync.Map[string, *sync.Mutex]),
		fsRoot:    fsRoot,
		allowList: globs,
		keys:      keys,
		shas:      new(xsync.Map[string, string]),
	}
}

type ModuleAttrs struct {
	MaxMemoryMib    uint32
	HostFunctionMap map[string]any
}

func (cache *ModuleCache) All() iter.Seq[*wasi.Module] {
	return func(yield func(*wasi.Module) bool) {
		seen := map[*wasi.Module]struct{}{}
		for _, ptr := range cache.mods.All() {
			if instance := ptr.Instance.Value(); instance != nil {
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
func (cache *ModuleCache) fromSource(ctx context.Context, key moduleKey, wasm []byte, attrs ModuleAttrs) (*wasi.Module, error) {
	mod, _ := cache.mods.LoadOrStore(key, &CachedModule{mutex: sync.RWMutex{}})

	mod.mutex.Lock()
	defer mod.mutex.Unlock()

	if instance := mod.Instance.Value(); instance != nil {
		return instance, nil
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

	mod.Instance = weak.Make(&instance)

	return &instance, nil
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

func (cache *ModuleCache) loadWasm(ctx context.Context, uri string, insecure bool) (data []byte, fromDisk bool, err error) {
	if compressed, err := os.ReadFile(cache.fsPath(uri)); err == nil {
		if data, err := internal.Gunzip(bytes.NewReader(compressed)); err == nil {
			return data, true, nil
		}
		// Corrupt cached file on disk: fall through to re-fetch and atomically replace it.
	}

	data, err = yoke.LoadWasmFromURL(ctx, uri, insecure)
	if err != nil {
		return nil, false, fmt.Errorf("failed to load wasm: %w", err)
	}

	return data, false, nil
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
			return mod, nil
		}
	}

	mutex, _ := cache.locks.LoadOrStore(params.URL, new(sync.Mutex))

	mutex.Lock()
	defer mutex.Unlock()

	if sha1, ok := cache.shas.Load(params.URL); ok {
		if mod := cache.pullFromCache(moduleKey{id: sha1, maxMemoryMib: params.Attrs.MaxMemoryMib}); mod != nil {
			return mod, nil
		}
	}

	wasm, fromDisk, err := cache.loadWasm(ctx, params.URL, params.Insecure)
	if err != nil {
		return nil, fmt.Errorf("failed to load remote wasm: %w", err)
	}

	if expected := cmp.Or(params.Checksum, internal.ChecksumFromPath(params.URL)); expected != "" {
		if actual := internal.SHA256HexString(wasm); !strings.EqualFold(expected, actual) {
			return nil, fmt.Errorf("failed to verify checksum for module: expected %q but got %q", expected, actual)
		}
	}

	if len(cache.keys) > 0 && (len(cache.allowList) == 0 || !cache.allowList.Match(params.URL)) {
		if err := xcrypto.VerifyModule(cache.keys, wasm); err != nil {
			return nil, fmt.Errorf("failed to verify module: %w", err)
		}
	}

	if !fromDisk {
		if err := cache.toDisk(params.URL, wasm); err != nil {
			return nil, fmt.Errorf("failed to cache module on disk: %w", err)
		}
	}

	key := moduleKey{id: internal.SHA1HexString(wasm), maxMemoryMib: params.Attrs.MaxMemoryMib}

	module, err := cache.fromSource(ctx, key, wasm, params.Attrs)
	if err != nil {
		return nil, err
	}

	cache.lru.Insert(key, module)
	cache.shas.Store(params.URL, key.id)

	return module, nil
}

func (cache ModuleCache) fsPath(uri string) string {
	return filepath.Join(cache.fsRoot, internal.SHA1HexString([]byte(uri)))
}

// toDisk atomically writes the gzipped wasm to the fs cache so that readers never observe a partial file.
func (cache ModuleCache) toDisk(url string, wasm []byte) error {
	var (
		compressed bytes.Buffer
		gw         = gzip.NewWriter(&compressed)
	)
	if _, err := gw.Write(wasm); err != nil {
		return fmt.Errorf("failed to gzip wasm data: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("failed to close gzip writer: %w", err)
	}

	dst := cache.fsPath(url)

	tmp, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename

	if _, err := tmp.Write(compressed.Bytes()); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to write gzip wasm to cache: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to chmod cache file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close cache file: %w", err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return fmt.Errorf("failed to move cache file into place: %w", err)
	}
	return nil
}

func (cache ModuleCache) pullFromCache(key moduleKey) *wasi.Module {
	if mod, ok := cache.lru.Find(key); ok && mod != nil {
		return mod
	}
	if cachedMod, _ := cache.mods.Load(key); cachedMod != nil {
		mod := cachedMod.Reference()
		if mod == nil {
			return nil
		}
		cache.lru.Insert(key, mod) // promote weak pool hits back into the lru
		return mod
	}
	return nil
}
