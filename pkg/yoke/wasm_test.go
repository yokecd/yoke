package yoke

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/oci"
	"github.com/yokecd/yoke/internal/x"
)

// Every way a gzipped module can arrive is inflated through the internal.MaxWasmSize cap.
func TestLoadWasmFromURLCapsInflatedSize(t *testing.T) {
	defer func(limit int) { internal.MaxWasmSize = limit }(internal.MaxWasmSize)
	internal.MaxWasmSize = 1 << 20

	big := make([]byte, 2<<20) // zeros: a ~2 KiB gzip that inflates past the cap

	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err := gw.Write(big)
	require.NoError(t, err)
	require.NoError(t, gw.Close())

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/encoded/") {
			w.Header().Set("Content-Encoding", "gzip") // inflated by net/http itself
		}
		_, _ = w.Write(gz.Bytes())
	}))
	defer web.Close()

	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	ociURL := "oci://" + strings.TrimPrefix(reg.URL, "http://") + "/flight:v1"
	_, err = oci.PushArtifact(t.Context(), oci.PushArtifactParams{URL: ociURL, Data: big, Insecure: true})
	require.NoError(t, err)

	for _, url := range []string{web.URL + "/flight.wasm.gz", web.URL + "/encoded/flight.wasm", ociURL} {
		_, err := LoadWasmFromURL(t.Context(), url, true)
		require.ErrorContains(t, err, "exceeds", url)
	}
}

func TestEvalFlightWithDeterministicWASI(t *testing.T) {
	flightPath := filepath.Join(t.TempDir(), "flight.wasm")
	require.NoError(t, x.X(
		"go build -o "+flightPath+" ../../cmd/yoke/internal/testing/flights/nondeterministic",
		x.Env("GOOS=wasip1", "GOARCH=wasm"),
	))

	params := EvalParams{
		Release: "reproducible-flight",
		Flight: FlightParams{
			Path:          flightPath,
			Deterministic: true,
		},
	}

	first, err := EvalFlight(context.Background(), params)
	require.NoError(t, err)
	second, err := EvalFlight(context.Background(), params)
	require.NoError(t, err)

	require.JSONEq(t, string(first), string(second))
}
