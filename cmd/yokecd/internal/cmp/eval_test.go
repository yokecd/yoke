package cmp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/home"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasi/host"
	"github.com/yokecd/yoke/internal/wasm/module"
	"github.com/yokecd/yoke/internal/x"
	"github.com/yokecd/yoke/internal/xcrypto"
	wasik8s "github.com/yokecd/yoke/pkg/flight/wasi/k8s"
	"github.com/yokecd/yoke/pkg/yoke"
)

func TestEvalEcho(t *testing.T) {
	wasm := buildMod(t, "echo")

	var hits atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write(wasm)
	}))
	defer source.Close()

	mods := cache.NewModuleCache(t.TempDir(), internal.Globs{"http://127.0.0.1*"}, nil)

	modCount := func() (count int) {
		for range mods.All() {
			count++
		}
		return count
	}

	echo, err := Eval(t.Context(), mods, nil, nil, ExecuteReq{
		Path:      source.URL,
		Release:   "foo",
		Namespace: "bar",
		Args:      []string{"a", "r", "g"},
		Env:       map[string]string{"FOO": "BAR"},
		Input:     "banana hamock",
	})
	require.NoError(t, err)

	require.JSONEq(
		t,
		`{
			"args": ["a","r","g"],
			"env": {
				"FOO":"BAR",
				"NAMESPACE":"bar",
				"YOKE_NAMESPACE":"bar",
				"YOKE_RELEASE":"foo",
				"YOKE_VERSION":"(devel)"
			 },
			"input":"banana hamock"
		}`,
		string(echo),
	)
	require.Equal(t, 1, modCount())

	_, err = Eval(t.Context(), mods, nil, nil, ExecuteReq{
		Path:      source.URL,
		Release:   "baz",
		Namespace: "default",
	})
	require.NoError(t, err)
	require.Equal(t, 1, modCount())
	require.EqualValues(t, 1, hits.Load(), "second evaluation must be served from the module cache")

	_, err = Eval(t.Context(), mods, nil, nil, ExecuteReq{
		Path:      "oci://ghcr.io/yokecd/example", // Not allowed by allow list.
		Release:   "baz",
		Namespace: "default",
	})
	require.True(t, cache.IsDisallowedModuleError(err), err)
	require.ErrorContains(t, err, `module "oci://ghcr.io/yokecd/example" not allowed`)
}

func TestEvalCodeSigning(t *testing.T) {
	wasm := buildMod(t, "echo")

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	fingerprint, err := xcrypto.PublicFingerprint(pub)
	require.NoError(t, err)

	signed, err := xcrypto.SignModule(priv, wasm, false)
	require.NoError(t, err)

	_, data := module.WithoutCustomSection(signed, module.PrefixSchematics+"signature")
	var payload struct {
		Fingerprint string
	}
	require.NoError(t, json.Unmarshal(data, &payload))
	require.Equal(t, payload.Fingerprint, fingerprint)

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/signed":
			_, _ = w.Write(signed)
		default:
			_, _ = w.Write(wasm)
		}
	}))
	defer source.Close()

	mods := cache.NewModuleCache(t.TempDir(), nil, xcrypto.PublicKeySet{fingerprint: pub})

	_, err = Eval(t.Context(), mods, nil, nil, ExecuteReq{Path: source.URL, Release: "foo", Namespace: "bar"})
	require.ErrorContains(t, err, "failed to verify module: module is unsigned")

	_, err = Eval(t.Context(), mods, nil, nil, ExecuteReq{Path: source.URL + "/signed", Release: "foo", Namespace: "bar"})
	require.NoError(t, err)
}

func TestEvalLookup(t *testing.T) {
	require.NoError(t, x.X("kind delete cluster --name yokecd-plugin-test"))
	require.NoError(t, x.X("kind create cluster --name yokecd-plugin-test"))

	wasm := buildMod(t, "lookup")

	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(wasm) }))
	defer source.Close()

	client, err := k8s.NewClientFromKubeConfig(home.Kubeconfig)
	require.NoError(t, err)

	mods := cache.NewModuleCache(t.TempDir(), nil, nil)
	hostFuncs := host.BuildFunctionMap(client)

	cm, err := client.Clientset.CoreV1().ConfigMaps("default").Create(
		t.Context(),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "test-cm"},
			Data:       map[string]string{"key": "value"},
		},
		metav1.CreateOptions{},
	)
	require.NoError(t, err)

	identifier, err := json.Marshal(wasik8s.ResourceIdentifier{
		Name:       cm.Name,
		Namespace:  cm.Namespace,
		Kind:       "ConfigMap",
		ApiVersion: "v1",
	})
	require.NoError(t, err)

	lookup := func(access yoke.ClusterAccessParams) ([]byte, error) {
		return Eval(t.Context(), mods, client, hostFuncs, ExecuteReq{
			Path:          source.URL,
			Release:       "foo",
			Namespace:     "bar",
			ClusterAccess: access,
			Input:         string(identifier),
		})
	}

	_, err = lookup(yoke.ClusterAccessParams{Enabled: false})
	require.ErrorContains(t, err, "access to the cluster has not been granted for this flight invocation")

	_, err = lookup(yoke.ClusterAccessParams{Enabled: true})
	require.ErrorContains(t, err, "forbidden: cannot access resource outside of target release ownership")

	data, err := lookup(yoke.ClusterAccessParams{Enabled: true, ResourceMatchers: []string{"ConfigMap"}})
	require.NoError(t, err)

	var actual corev1.ConfigMap
	require.NoError(t, json.Unmarshal(data, &actual))
	require.Equal(t, "value", actual.Data["key"])
}

func TestLimiter(t *testing.T) {
	release, err := Limiter(nil).Acquire(t.Context())
	require.NoError(t, err, "a nil limiter is unlimited")
	release()
	require.Nil(t, NewLimiter(0))

	limiter := NewLimiter(1)

	release, err = limiter.Acquire(t.Context())
	require.NoError(t, err)

	// The only slot is held: a second acquire waits and gives up when its context ends.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = limiter.Acquire(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// A waiter gets the slot as soon as it is released.
	acquired := make(chan error, 1)
	go func() {
		r, err := limiter.Acquire(t.Context())
		if err == nil {
			r()
		}
		acquired <- err
	}()
	select {
	case <-acquired:
		t.Fatal("acquired a slot that is still held")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	require.NoError(t, <-acquired)
}
