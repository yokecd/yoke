package cmp

import (
	"archive/tar"
	"compress/gzip"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	cmppb "github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin"
)

type RepoTgzWithMeta struct {
	Metadata *cmppb.ManifestRequestMetadata
	Tar      tar.Reader
}

type AppStreamRequestSource interface {
	Receive() (*cmppb.AppStreamRequest, error)
}

type ChunkReader struct {
	AppStreamRequestSource
	Chunk []byte
}

func (reader *ChunkReader) Read(data []byte) (int, error) {
	for len(reader.Chunk) == 0 {
		req, err := reader.Receive()
		if err != nil {
			return 0, err
		}
		if file := req.GetFile(); file != nil {
			reader.Chunk = file.Chunk
		}
	}
	n := copy(data, reader.Chunk)
	reader.Chunk = reader.Chunk[n:]
	return n, nil
}

func (reader *ChunkReader) WriteTo(w io.Writer) (total int64, err error) {
	defer func() {
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}()
	for {
		req, err := reader.Receive()
		if err != nil {
			return total, err
		}
		if file := req.GetFile(); file != nil {
			reader.Chunk = file.Chunk
		}
		for len(reader.Chunk) > 0 {
			n, err := w.Write(reader.Chunk)
			total += int64(n)
			if err != nil {
				return total, err
			}
			reader.Chunk = reader.Chunk[n:]
		}
	}
}

type ApplicationRenderRequest struct {
	Metadata *cmppb.ManifestRequestMetadata
	RepoTGZ  io.Reader
	hash     hash.Hash
}

func (request ApplicationRenderRequest) Hash() (string, error) {
	if _, err := io.Copy(io.Discard, request.RepoTGZ); err != nil {
		return "", fmt.Errorf("failed to drain tgz stream: %w", err)
	}
	return hex.EncodeToString(request.hash.Sum(nil)), nil
}

// tarName normalizes a tar header name the same way ArgoCD's untar does.
func tarName(name string) string {
	return strings.TrimPrefix(path.Clean(name), "/")
}

func scanFiles(r io.Reader, wanted []string) (files map[string][]byte, err error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read repository gzip stream: %w", err)
	}

	tr := tar.NewReader(gz)

	files = make(map[string][]byte, len(wanted))
	for len(files) < len(wanted) {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read repository tar stream: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		name := tarName(header.Name)
		if !slices.Contains(wanted, name) {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("failed to read %q from repository stream: %w", name, err)
		}
		files[name] = data
	}
	return files, nil
}

// extract untars the tgz stream into a new directory under <tmp>/repo (/tmp/repo in the container). The caller removes it.
func extract(r io.Reader) (string, error) {
	base := filepath.Join(os.TempDir(), "repo")
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(base, "*")
	if err != nil {
		return "", err
	}
	if err := untar(r, dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// untar extracts a tgz stream into dst. All writes go through os.Root so entries cannot escape dst.
// Symlinks are kept, but every one must resolve inside dst: go build follows them without os.Root.
func untar(r io.Reader, dst string) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()

	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("failed to read repository gzip stream: %w", err)
	}
	tr := tar.NewReader(gz)

	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read repository tar stream: %w", err)
		}

		name := tarName(header.Name)
		if name == "." || name == "" {
			continue
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
				return err
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return fmt.Errorf("failed to write %q: %w", name, err)
			}
		}
	}
}
