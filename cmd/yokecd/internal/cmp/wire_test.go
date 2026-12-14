package cmp

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func cat(parts ...[]byte) []byte {
	var b []byte
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

func TestWireGolden(t *testing.T) {
	env := []byte{0x0a, 0x01, 'A', 0x12, 0x01, '1'} // EnvEntry{name: "A", value: "1"}
	md := cat(
		[]byte{0x0a, 0x03, 'a', 'p', 'p'}, // 1 appName
		[]byte{0x12, 0x01, 'x'},           // 2 appRelPath
		[]byte{0x1a, 0x01, 'c'},           // 3 checksum
		[]byte{0x20, 0xac, 0x02},          // 4 size = 300
		[]byte{0x2a, 0x06}, env,           // 5 env
	)

	for _, tc := range []struct {
		Name    string
		Message message
		Empty   func() message
		Golden  []byte
	}{
		{
			Name:    "metadata",
			Message: &appStreamRequest{Metadata: &manifestRequestMetadata{AppName: "app", AppRelPath: "x", Checksum: "c", Size: 300, Env: []envEntry{{Name: "A", Value: "1"}}}},
			Empty:   func() message { return new(appStreamRequest) },
			Golden:  cat([]byte{0x0a, byte(len(md))}, md),
		},
		{
			Name:    "file",
			Message: &appStreamRequest{File: &file{Chunk: []byte("hi")}},
			Empty:   func() message { return new(appStreamRequest) },
			Golden:  []byte{0x12, 0x04, 0x0a, 0x02, 'h', 'i'},
		},
		{
			Name:    "check plugin configuration",
			Message: &checkPluginConfigurationResponse{IsDiscoveryConfigured: true, ProvideGitCreds: true},
			Empty:   func() message { return new(checkPluginConfigurationResponse) },
			Golden:  []byte{0x08, 0x01, 0x10, 0x01},
		},
		{
			Name:    "check plugin configuration defaults",
			Message: &checkPluginConfigurationResponse{},
			Empty:   func() message { return new(checkPluginConfigurationResponse) },
			Golden:  nil,
		},
		{
			Name:    "manifest response",
			Message: &manifestResponse{Manifests: []string{"a", "b"}, SourceType: "Plugin"},
			Empty:   func() message { return new(manifestResponse) },
			Golden:  []byte{0x0a, 0x01, 'a', 0x0a, 0x01, 'b', 0x12, 0x06, 'P', 'l', 'u', 'g', 'i', 'n'},
		},
		{
			Name:    "parameters announcement",
			Message: &parametersAnnouncementResponse{},
			Empty:   func() message { return new(parametersAnnouncementResponse) },
			Golden:  nil,
		},
		{
			Name:    "empty",
			Message: &empty{},
			Empty:   func() message { return new(empty) },
			Golden:  nil,
		},
	} {
		t.Run(tc.Name, func(t *testing.T) {
			require.Equal(t, tc.Golden, tc.Message.marshal())

			decoded := tc.Empty()
			require.NoError(t, decoded.unmarshal(tc.Golden))
			require.Equal(t, tc.Message, decoded)
		})
	}
}

func TestWireSkipsUnknownFields(t *testing.T) {
	unknown := func(b []byte) []byte {
		b = protowire.AppendTag(b, 15, protowire.VarintType)
		b = protowire.AppendVarint(b, 1<<40)
		b = protowire.AppendTag(b, 16, protowire.Fixed32Type)
		b = protowire.AppendFixed32(b, 7)
		b = protowire.AppendTag(b, 17, protowire.Fixed64Type)
		b = protowire.AppendFixed64(b, 7)
		b = protowire.AppendTag(b, 18, protowire.BytesType)
		b = protowire.AppendString(b, "future")
		b = protowire.AppendTag(b, 19, protowire.StartGroupType)
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, 1)
		b = protowire.AppendTag(b, 19, protowire.EndGroupType)
		// Known field number with an unexpected wire type is ignored too.
		b = protowire.AppendTag(b, 1, protowire.Fixed32Type)
		return protowire.AppendFixed32(b, 1)
	}

	md := unknown((&manifestRequestMetadata{AppName: "app", Size: 42}).marshal())
	md = protowire.AppendTag(md, 5, protowire.BytesType)
	md = protowire.AppendBytes(md, unknown((&envEntry{Name: "K", Value: "V"}).marshal()))

	req := protowire.AppendTag(nil, 1, protowire.BytesType)
	req = unknown(protowire.AppendBytes(req, md))

	var decoded appStreamRequest
	require.NoError(t, decoded.unmarshal(req))
	require.Equal(t, appStreamRequest{Metadata: &manifestRequestMetadata{AppName: "app", Size: 42, Env: []envEntry{{Name: "K", Value: "V"}}}}, decoded)

	require.NoError(t, new(empty).unmarshal(unknown(nil)))

	var truncated appStreamRequest
	require.Error(t, truncated.unmarshal(req[:len(req)-1]))
}
