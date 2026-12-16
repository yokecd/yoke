package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

// MaxWasmSize caps how much ReadAllWasm reads, so a small gzip bomb cannot exhaust memory. A var for tests.
var MaxWasmSize = 512 << 20

// ReadAllWasm is io.ReadAll capped at MaxWasmSize. Use it wherever wasm is read or inflated.
func ReadAllWasm(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(MaxWasmSize)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxWasmSize {
		return nil, fmt.Errorf("wasm module exceeds the %d MiB limit", MaxWasmSize>>20)
	}
	return data, nil
}

type (
	stdoutKey struct{}
	stderrKey struct{}
	stdinKey  struct{}
)

func WithStdio(ctx context.Context, out, err io.Writer, in io.Reader) context.Context {
	ctx = WithStdout(ctx, out)
	ctx = WithStderr(ctx, err)
	ctx = WithStdin(ctx, in)
	return ctx
}

func WithStdout(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, stdoutKey{}, w)
}

func Stdout(ctx context.Context) io.Writer {
	w, ok := ctx.Value(stdoutKey{}).(io.Writer)
	if !ok {
		return os.Stdout
	}
	return w
}

func WithStderr(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, stderrKey{}, w)
}

func Stderr(ctx context.Context) io.Writer {
	w, ok := ctx.Value(stderrKey{}).(io.Writer)
	if !ok {
		return os.Stderr
	}
	return w
}

func WithStdin(ctx context.Context, r io.Reader) context.Context {
	return context.WithValue(ctx, stdinKey{}, r)
}

func Stdin(ctx context.Context) io.Reader {
	r, ok := ctx.Value(stdinKey{}).(io.Reader)
	if !ok {
		return os.Stdin
	}
	return r
}

func JSONReader(value any) io.Reader {
	data, err := json.Marshal(value)
	if err != nil {
		pr, pw := io.Pipe()
		pw.CloseWithError(err)
		return pr
	}
	return bytes.NewReader(data)
}
