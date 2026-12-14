package cmp

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// benchRepo returns a tgz of a real ArgoCD monorepo when available (YOKECD_BENCH_REPO, default below),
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

	root := cmp.Or(os.Getenv("YOKECD_BENCH_REPO"), "/home/brbik/github/prorocketeers/argo-repo-rock8cloud")
	if _, err := os.Stat(root); err == nil {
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

// benchServer serves GenerateManifest with a handler that only receives the repository in the given mode,
// isolating stream handling from flight evaluation.
func benchServer(b *testing.B, receive func(repo *repoStream) error) *grpc.ClientConn {
	b.Helper()

	dir, err := os.MkdirTemp("", "cmpbench")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })

	listener, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	if err != nil {
		b.Fatal(err)
	}

	server := grpc.NewServer(grpc.ForceServerCodecV2(codec{}), grpc.MaxRecvMsgSize(100<<20))
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: serviceName,
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "GenerateManifest",
			ClientStreams: true,
			Handler: func(_ any, stream grpc.ServerStream) error {
				var req appStreamRequest
				if err := stream.RecvMsg(&req); err != nil {
					return err
				}
				repo := newRepoStream(stream)
				defer func() { _ = repo.drain() }()
				if err := receive(repo); err != nil {
					return err
				}
				if err := repo.drain(); err != nil {
					return err
				}
				if err := repo.verify(req.Metadata.Checksum); err != nil {
					return err
				}
				return stream.SendMsg(&manifestResponse{})
			},
		}},
	}, nil)
	go func() { _ = server.Serve(listener) }()
	b.Cleanup(server.Stop)

	conn, err := grpc.NewClient(
		"unix://"+listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodecV2(codec{})),
	)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	return conn
}

func BenchmarkReceiveRepo(b *testing.B) {
	tgz, last, files := benchRepo(b)
	sum := checksum(tgz)
	b.Logf("repo: %d files, %.2f MB tgz, scanning for %q", files, float64(len(tgz))/1e6, last)

	modes := []struct {
		Name    string
		Receive func(*repoStream) error
	}{
		{
			Name: "untar-to-disk",
			Receive: func(repo *repoStream) error {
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
			Receive: func(repo *repoStream) error {
				files, _, err := scanFiles(repo, map[string]int64{last: maxInputFileSize})
				if err == nil && len(files) != 1 {
					err = fmt.Errorf("expected to find %q", last)
				}
				return err
			},
		},
		{
			Name:    "discard",
			Receive: func(*repoStream) error { return nil },
		},
	}

	for _, mode := range modes {
		conn := benchServer(b, mode.Receive)
		for _, chunkSize := range []int{1 << 10, 256 << 10} {
			b.Run(fmt.Sprintf("%s/chunk=%dKiB", mode.Name, chunkSize>>10), func(b *testing.B) {
				b.SetBytes(int64(len(tgz)))
				b.ReportAllocs()
				for b.Loop() {
					var resp manifestResponse
					if err := call(context.Background(), conn, "GenerateManifest", &manifestRequestMetadata{Checksum: sum}, tgz, chunkSize, &resp); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
