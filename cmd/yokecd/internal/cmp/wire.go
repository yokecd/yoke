package cmp

// Hand-rolled protobuf wire format for ArgoCD's plugin.ConfigManagementPluginService (cmpserver/apiclient/plugin.proto).
// protowire instead of generated code or importing argo-cd; the handful of messages below is the whole contract.

import (
	"context"
	"fmt"

	"google.golang.org/grpc"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
)

const serviceName = "plugin.ConfigManagementPluginService"

type message interface {
	marshal() []byte
	unmarshal([]byte) error
}

// codec replaces grpc's default proto codec (which requires generated proto.Message types).
// Unmarshal gets a freshly materialized slice, so decoded byte fields may alias it safely.
type codec struct{}

func (codec) Name() string { return "proto" }

func (codec) Marshal(v any) (mem.BufferSlice, error) {
	m, ok := v.(message)
	if !ok {
		return nil, fmt.Errorf("cmp codec: cannot marshal %T", v)
	}
	return mem.BufferSlice{mem.SliceBuffer(m.marshal())}, nil
}

func (codec) Unmarshal(data mem.BufferSlice, v any) error {
	m, ok := v.(message)
	if !ok {
		return fmt.Errorf("cmp codec: cannot unmarshal into %T", v)
	}
	return m.unmarshal(data.Materialize())
}

// empty is google.protobuf.Empty.
type empty struct{}

func (*empty) marshal() []byte          { return nil }
func (*empty) unmarshal(b []byte) error { return walk(b, nil) }

// envEntry: 1 name, 2 value.
type envEntry struct {
	Name, Value string
}

func (m *envEntry) marshal() []byte {
	var b []byte
	b = appendString(b, 1, m.Name)
	b = appendString(b, 2, m.Value)
	return b
}

func (m *envEntry) unmarshal(b []byte) error {
	*m = envEntry{} // proto semantics: decoding replaces the message.
	return walk(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) {
		switch {
		case num == 1 && typ == protowire.BytesType:
			m.Name = string(v)
		case num == 2 && typ == protowire.BytesType:
			m.Value = string(v)
		}
	})
}

// manifestRequestMetadata: 1 appName, 2 appRelPath, 3 checksum, 4 size, 5 env.
type manifestRequestMetadata struct {
	AppName    string
	AppRelPath string
	Checksum   string
	Size       int64
	Env        []envEntry
}

func (m *manifestRequestMetadata) marshal() []byte {
	var b []byte
	b = appendString(b, 1, m.AppName)
	b = appendString(b, 2, m.AppRelPath)
	b = appendString(b, 3, m.Checksum)
	if m.Size != 0 {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(m.Size))
	}
	for _, e := range m.Env {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendBytes(b, e.marshal())
	}
	return b
}

func (m *manifestRequestMetadata) unmarshal(b []byte) error {
	*m = manifestRequestMetadata{} // proto semantics: decoding replaces the message.
	var errs []error
	err := walk(b, func(num protowire.Number, typ protowire.Type, v []byte, n uint64) {
		switch {
		case num == 1 && typ == protowire.BytesType:
			m.AppName = string(v)
		case num == 2 && typ == protowire.BytesType:
			m.AppRelPath = string(v)
		case num == 3 && typ == protowire.BytesType:
			m.Checksum = string(v)
		case num == 4 && typ == protowire.VarintType:
			m.Size = int64(n)
		case num == 5 && typ == protowire.BytesType:
			var e envEntry
			if err := e.unmarshal(v); err != nil {
				errs = append(errs, err)
			}
			m.Env = append(m.Env, e)
		}
	})
	if err == nil && len(errs) > 0 {
		err = errs[0]
	}
	return err
}

// appStreamRequest: oneof { 1 metadata, 2 file{1 chunk} }.
type appStreamRequest struct {
	Metadata *manifestRequestMetadata
	File     *file
}

type file struct {
	Chunk []byte
}

func (m *file) marshal() []byte {
	return appendBytes(nil, 1, m.Chunk)
}

func (m *file) unmarshal(b []byte) error {
	*m = file{} // proto semantics: decoding replaces the message.
	return walk(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) {
		if num == 1 && typ == protowire.BytesType {
			m.Chunk = v
		}
	})
}

func (m *appStreamRequest) marshal() []byte {
	switch {
	case m.Metadata != nil:
		b := protowire.AppendTag(nil, 1, protowire.BytesType)
		return protowire.AppendBytes(b, m.Metadata.marshal())
	case m.File != nil:
		b := protowire.AppendTag(nil, 2, protowire.BytesType)
		return protowire.AppendBytes(b, m.File.marshal())
	}
	return nil
}

func (m *appStreamRequest) unmarshal(b []byte) error {
	*m = appStreamRequest{} // proto semantics: decoding replaces the message.
	var errs []error
	err := walk(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) {
		if typ != protowire.BytesType {
			return
		}
		switch num {
		case 1:
			m.Metadata, m.File = new(manifestRequestMetadata), nil
			errs = append(errs, m.Metadata.unmarshal(v))
		case 2:
			m.File, m.Metadata = new(file), nil
			errs = append(errs, m.File.unmarshal(v))
		}
	})
	for _, e := range errs {
		if e != nil && err == nil {
			err = e
		}
	}
	return err
}

// checkPluginConfigurationResponse: 1 isDiscoveryConfigured, 2 provideGitCreds.
type checkPluginConfigurationResponse struct {
	IsDiscoveryConfigured bool
	ProvideGitCreds       bool
}

func (m *checkPluginConfigurationResponse) marshal() []byte {
	var b []byte
	b = appendBool(b, 1, m.IsDiscoveryConfigured)
	b = appendBool(b, 2, m.ProvideGitCreds)
	return b
}

func (m *checkPluginConfigurationResponse) unmarshal(b []byte) error {
	*m = checkPluginConfigurationResponse{} // proto semantics: decoding replaces the message.
	return walk(b, func(num protowire.Number, typ protowire.Type, _ []byte, n uint64) {
		switch {
		case num == 1 && typ == protowire.VarintType:
			m.IsDiscoveryConfigured = n != 0
		case num == 2 && typ == protowire.VarintType:
			m.ProvideGitCreds = n != 0
		}
	})
}

// manifestResponse: 1 manifests (repeated), 2 sourceType.
type manifestResponse struct {
	Manifests  []string
	SourceType string
}

func (m *manifestResponse) marshal() []byte {
	var b []byte
	for _, manifest := range m.Manifests {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, manifest)
	}
	return appendString(b, 2, m.SourceType)
}

func (m *manifestResponse) unmarshal(b []byte) error {
	*m = manifestResponse{} // proto semantics: decoding replaces the message.
	return walk(b, func(num protowire.Number, typ protowire.Type, v []byte, _ uint64) {
		switch {
		case num == 1 && typ == protowire.BytesType:
			m.Manifests = append(m.Manifests, string(v))
		case num == 2 && typ == protowire.BytesType:
			m.SourceType = string(v)
		}
	})
}

// parametersAnnouncementResponse: we announce no parameters, so it is always empty on the wire.
type parametersAnnouncementResponse struct{}

func (*parametersAnnouncementResponse) marshal() []byte          { return nil }
func (*parametersAnnouncementResponse) unmarshal(b []byte) error { return walk(b, nil) }

// walk iterates over the fields of b, calling fn with the raw value of each one.
// For BytesType fields v holds the payload, for varint/fixed fields n holds the number.
// Unknown fields and wire types are skipped so newer ArgoCD versions stay compatible.
func walk(b []byte, fn func(num protowire.Number, typ protowire.Type, v []byte, n uint64)) error {
	for len(b) > 0 {
		num, typ, tagLen := protowire.ConsumeTag(b)
		if tagLen < 0 {
			return protowire.ParseError(tagLen)
		}
		b = b[tagLen:]

		var (
			v      []byte
			n      uint64
			valLen int
		)
		switch typ {
		case protowire.BytesType:
			v, valLen = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			n, valLen = protowire.ConsumeVarint(b)
		default:
			valLen = protowire.ConsumeFieldValue(num, typ, b)
		}
		if valLen < 0 {
			return protowire.ParseError(valLen)
		}
		b = b[valLen:]

		if fn != nil {
			fn(num, typ, v, n)
		}
	}
	return nil
}

func appendString(b []byte, num protowire.Number, s string) []byte {
	if s == "" {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendString(b, s)
}

func appendBytes(b []byte, num protowire.Number, v []byte) []byte {
	if len(v) == 0 {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.BytesType)
	return protowire.AppendBytes(b, v)
}

func appendBool(b []byte, num protowire.Number, v bool) []byte {
	if !v {
		return b
	}
	b = protowire.AppendTag(b, num, protowire.VarintType)
	return protowire.AppendVarint(b, protowire.EncodeBool(v))
}

// pluginService is the method set behind serviceDesc.
type pluginService interface {
	checkPluginConfiguration(*empty) (*checkPluginConfigurationResponse, error)
	generateManifest(grpc.ServerStream) error
	getParametersAnnouncement(grpc.ServerStream) error
}

var serviceDesc = grpc.ServiceDesc{
	ServiceName: serviceName,
	HandlerType: (*pluginService)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "CheckPluginConfiguration",
			Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
				in := new(empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				// interceptor ignored, the server installs none.
				return srv.(pluginService).checkPluginConfiguration(in)
			},
		},
	},
	Streams: []grpc.StreamDesc{
		{
			StreamName:    "GenerateManifest",
			ClientStreams: true,
			Handler:       func(srv any, stream grpc.ServerStream) error { return srv.(pluginService).generateManifest(stream) },
		},
		{
			StreamName:    "GetParametersAnnouncement",
			ClientStreams: true,
			Handler: func(srv any, stream grpc.ServerStream) error {
				return srv.(pluginService).getParametersAnnouncement(stream)
			},
		},
	},
	Metadata: "cmpserver/plugin/plugin.proto",
}
