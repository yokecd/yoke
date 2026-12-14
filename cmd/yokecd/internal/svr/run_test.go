package svr

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/home"
	"github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/internal/wasi/cache"
	"github.com/yokecd/yoke/internal/wasm/module"
	"github.com/yokecd/yoke/internal/x"
	"github.com/yokecd/yoke/internal/xcrypto"
	wasik8s "github.com/yokecd/yoke/pkg/flight/wasi/k8s"
	"github.com/yokecd/yoke/pkg/yoke"
)

func TestPluginServer(t *testing.T) {
	require.NoError(t, x.X("go build -o ./test_output/echo.wasm ../testing/mods/echo", x.Env("GOOS=wasip1", "GOARCH=wasm")))

	wasm, err := os.ReadFile("./test_output/echo.wasm")
	require.NoError(t, err)

	sourceServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(wasm)
	}))
	defer sourceServer.Close()

	sourceServer.Listener, err = net.Listen("tcp", ":6663")
	require.NoError(t, err)

	sourceServer.Start()

	var stdout bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(&stdout, t.Output()), nil))

	globs := internal.Globs{"http://localhost*"}
	mods := cache.NewModuleCache("./test_output", globs, nil)

	modCount := func() (count int) {
		for range mods.All() {
			count++
		}
		return count
	}

	svr := httptest.NewUnstartedServer(Handler(mods, logger, nil, nil))
	defer svr.Close()

	// Match Exec's hardcoded default.
	svr.Listener, err = net.Listen("tcp", ":3666")
	require.NoError(t, err)

	svr.Start()

	echo, err := Exec(context.Background(), ExecuteReq{
		Path:      "http://localhost:6663",
		Release:   "foo",
		Namespace: "bar",
		Args:      []string{"a", "r", "g"},
		Env: map[string]string{
			"FOO": "BAR",
		},
		Input: "banana hamock",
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

	_, err = Exec(context.Background(), ExecuteReq{
		Path:      "http://localhost:6663",
		Release:   "baz",
		Namespace: "default",
	})
	require.NoError(t, err)

	require.Equal(t, 1, modCount())

	_, err = Exec(context.Background(), ExecuteReq{
		Path:      "oci://ghcr.io/yokecd/example", // Not allowed by allow list.
		Release:   "baz",
		Namespace: "default",
	})
	require.ErrorContains(t, err, `error: module "oci://ghcr.io/yokecd/example" not allowed`)

	type Log struct {
		Elapsed metav1.Duration `json:"elapsed"`
		Code    int             `json:"code"`
	}

	var logs []Log
	decoder := json.NewDecoder(&stdout)
	for {
		var log Log
		if err := decoder.Decode(&log); err == io.EOF {
			break
		}
		logs = append(logs, log)
	}

	require.Len(t, logs, 3)
	require.True(t, logs[0].Elapsed.Duration > logs[1].Elapsed.Duration, "expected compile time to be greater than cache time")
	require.Equal(t, 403, logs[2].Code)
}

func TestPluginServerLookup(t *testing.T) {
	require.NoError(t, x.X("kind delete cluster --name yokecd-plugin-test"))
	require.NoError(t, x.X("kind create cluster --name yokecd-plugin-test"))

	require.NoError(t, x.X("go build -o ./test_output/lookup.wasm ../testing/mods/lookup", x.Env("GOOS=wasip1", "GOARCH=wasm")))

	wasm, err := os.ReadFile("./test_output/lookup.wasm")
	require.NoError(t, err)

	sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(wasm)
	}))
	defer sourceServer.Close()

	var stdout bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&stdout, nil))

	mods := cache.NewModuleCache("./test_output", nil, nil)

	client, err := k8s.NewClientFromKubeConfig(home.Kubeconfig)
	require.NoError(t, err)

	svr := httptest.NewUnstartedServer(Handler(mods, logger, client, nil))
	defer svr.Close()

	listener, err := net.Listen("tcp", ":3666")
	require.NoError(t, err)

	// Match Exec's hardcoded default.
	svr.Listener = listener
	svr.Start()

	cmIntf := client.Clientset.CoreV1().ConfigMaps("default")

	cm, err := cmIntf.Create(
		t.Context(),
		&corev1.ConfigMap{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "v1",
				Kind:       "ConfigMap",
			},
			ObjectMeta: metav1.ObjectMeta{Name: "test-cm"},
			Data:       map[string]string{"key": "value"},
		},
		metav1.CreateOptions{},
	)
	require.NoError(t, err)

	identifer := wasik8s.ResourceIdentifier{
		Name:       cm.Name,
		Namespace:  cm.Namespace,
		Kind:       "ConfigMap",
		ApiVersion: "v1",
	}

	identifierBytes, err := json.Marshal(identifer)
	require.NoError(t, err)

	_, err = Exec(context.Background(), ExecuteReq{
		Path:          sourceServer.URL,
		Release:       "foo",
		Namespace:     "bar",
		ClusterAccess: yoke.ClusterAccessParams{Enabled: false},
		Input:         string(identifierBytes),
	})
	require.ErrorContains(t, err, "access to the cluster has not been granted for this flight invocation")

	_, err = Exec(context.Background(), ExecuteReq{
		Path:          sourceServer.URL,
		Release:       "foo",
		Namespace:     "bar",
		ClusterAccess: yoke.ClusterAccessParams{Enabled: true},
		Input:         string(identifierBytes),
	})
	require.ErrorContains(t, err, "forbidden: cannot access resource outside of target release ownership")

	data, err := Exec(context.Background(), ExecuteReq{
		Path:          sourceServer.URL,
		Release:       "foo",
		Namespace:     "bar",
		ClusterAccess: yoke.ClusterAccessParams{Enabled: true, ResourceMatchers: []string{"ConfigMap"}},
		Input:         string(identifierBytes),
	})
	require.NoError(t, err)

	var actual corev1.ConfigMap
	require.NoError(t, json.Unmarshal(data, &actual))

	require.Equal(t, "value", actual.Data["key"])
}

func TestCodeSigning(t *testing.T) {
	require.NoError(t, x.X("go build -o ./test_output/echo.wasm ../testing/mods/echo", x.Env("GOOS=wasip1", "GOARCH=wasm")))

	wasm, err := os.ReadFile("./test_output/echo.wasm")
	require.NoError(t, err)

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

	sourceServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/signed":
			_, _ = w.Write(signed)
		default:
			_, _ = w.Write(wasm)
		}
	}))
	defer sourceServer.Close()

	sourceServer.Listener, err = net.Listen("tcp", ":6663")
	require.NoError(t, err)

	sourceServer.Start()

	var stdout bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(io.MultiWriter(&stdout, t.Output()), nil))

	require.NoError(t, os.RemoveAll("./test_output"))
	require.NoError(t, os.Mkdir("./test_output", 0o755))

	mods := cache.NewModuleCache("./test_output", nil, xcrypto.PublicKeySet{fingerprint: pub})

	svr := httptest.NewUnstartedServer(Handler(mods, logger, nil, nil))
	defer svr.Close()

	// Match Exec's hardcoded default.
	svr.Listener, err = net.Listen("tcp", ":3666")
	require.NoError(t, err)

	svr.Start()

	_, err = Exec(context.Background(), ExecuteReq{
		Path:      "http://localhost:6663",
		Release:   "foo",
		Namespace: "bar",
	})
	require.ErrorContains(t, err, "error: failed to verify module: module is unsigned")

	_, err = Exec(context.Background(), ExecuteReq{
		Path:      "http://localhost:6663/signed",
		Release:   "foo",
		Namespace: "bar",
	})
	require.NoError(t, err)
}

func TestExecConcurrencyLimit(t *testing.T) {
	handler := Handler(cache.NewModuleCache(t.TempDir(), nil, nil), slog.New(slog.DiscardHandler), nil, NewLimiter(1))

	// The first request holds the only slot while its body is still being read.
	body, writer := io.Pipe()
	first := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("POST", "/exec", body))
		first <- rec.Code
	}()

	// Wait until the first request is blocked inside the handler holding the slot.
	time.Sleep(50 * time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("POST", "/exec", strings.NewReader("{")).WithContext(ctx))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "second request must wait for a slot and give up when its context ends")

	select {
	case <-first:
		t.Fatal("first request finished early")
	default:
	}

	require.NoError(t, writer.CloseWithError(io.ErrUnexpectedEOF))
	require.Equal(t, http.StatusBadRequest, <-first)

	// The slot is released: the next request reaches body decoding.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("POST", "/exec", strings.NewReader("{")))
	require.Equal(t, http.StatusBadRequest, rec.Code)
}
