package internal

import (
	"bytes"
	"compress/gzip"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGunzip(t *testing.T) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write([]byte("hello world"))
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	valid := buf.Bytes()

	t.Run("valid", func(t *testing.T) {
		got, err := Gunzip(bytes.NewReader(valid))
		require.NoError(t, err)
		require.Equal(t, []byte("hello world"), got)
	})

	t.Run("corrupt crc", func(t *testing.T) {
		corrupt := bytes.Clone(valid)
		corrupt[len(corrupt)-6] ^= 0xff // flip a byte in the CRC32 trailer
		_, err := Gunzip(bytes.NewReader(corrupt))
		require.Error(t, err)
	})

	t.Run("truncated trailer", func(t *testing.T) {
		truncated := valid[:len(valid)-4]
		_, err := Gunzip(bytes.NewReader(truncated))
		require.Error(t, err)
	})
}
