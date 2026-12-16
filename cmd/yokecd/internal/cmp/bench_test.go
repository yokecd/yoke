package cmp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	cmppb "github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin"
	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin/pluginconnect"
)

// benchRepo returns a tgz of a real ArgoCD monorepo when YOKECD_BENCH_REPO is set,
// otherwise a generated tree of the same shape (1,559 files, ~12 MB). It also returns the last regular file
// in the archive, the worst case for the selective scan.
func benchRepo(b *testing.B) (tgz []byte, last string, files int) {
	b.Helper()

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			b.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			b.Fatal(err)
		}
		last, files = name, files+1
	}

	if root := os.Getenv("YOKECD_BENCH_REPO"); root != "" {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if !d.Type().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			add(filepath.ToSlash(rel), data)
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
	} else {
		for i := range 1559 {
			var doc strings.Builder
			for doc.Len() < 8<<10 {
				fmt.Fprintf(&doc, "key-%d-%d: value-%d # %x\n", i, doc.Len(), i*doc.Len(), i^doc.Len())
			}
			add(fmt.Sprintf("apps/app-%03d/env-%d/values-%d.yaml", i/20, i%5, i), []byte(doc.String()))
		}
	}

	if err := tw.Close(); err != nil {
		b.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes(), last, files
}

// benchService serves GenerateManifest with a handler that only receives the repository in the given mode,
// isolating stream handling from flight evaluation.
type benchService struct {
	pluginconnect.UnimplementedConfigManagementPluginServiceHandler
	receive func(repo io.Reader) error
}

func (s benchService) GenerateManifest(_ context.Context, stream pluginconnect.ConfigManagementPluginServiceGenerateManifestServerStream) (*cmppb.ManifestResponse, error) {
	request, err := UnwrapStream(stream)
	if err != nil {
		return nil, err
	}
	if err := s.receive(request.RepoTGZ); err != nil {
		return nil, err
	}
	actual, err := request.Hash()
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(actual, request.Metadata.Checksum) {
		return nil, fmt.Errorf("checksum mismatch: expected %s but got %s", request.Metadata.Checksum, actual)
	}
	return &cmppb.ManifestResponse{}, nil
}

func benchServer(b *testing.B, receive func(repo io.Reader) error) pluginconnect.ConfigManagementPluginServiceClient {
	b.Helper()
	server := connect.NewServer()
	pluginconnect.RegisterConfigManagementPluginServiceHandler(server, benchService{receive: receive})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(100<<20))
	return serve(b, mux)
}

func BenchmarkReceiveRepo(b *testing.B) {
	tgz, last, files := benchRepo(b)
	sum := checksum(tgz)
	b.Logf("repo: %d files, %.2f MB tgz, scanning for %q", files, float64(len(tgz))/1e6, last)

	modes := []struct {
		Name    string
		Receive func(io.Reader) error
	}{
		{
			Name: "untar-to-disk",
			Receive: func(repo io.Reader) error {
				dir, err := os.MkdirTemp("", "cmpbench-untar")
				if err != nil {
					return err
				}
				defer os.RemoveAll(dir)
				return untar(repo, dir)
			},
		},
		{
			Name: "scan-in-memory",
			Receive: func(repo io.Reader) error {
				files, err := scanFiles(repo, []string{last})
				if err == nil && len(files) != 1 {
					err = fmt.Errorf("expected to find %q", last)
				}
				return err
			},
		},
		{
			Name:    "discard",
			Receive: func(io.Reader) error { return nil },
		},
	}

	for _, mode := range modes {
		conn := benchServer(b, mode.Receive)
		for _, chunkSize := range []int{1 << 10, 256 << 10} {
			b.Run(fmt.Sprintf("%s/chunk=%dKiB", mode.Name, chunkSize>>10), func(b *testing.B) {
				b.SetBytes(int64(len(tgz)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := generateCtx(context.Background(), conn, &cmppb.ManifestRequestMetadata{Checksum: sum}, tgz, chunkSize); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
