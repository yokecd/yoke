package cmp

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp/gen/plugin/pluginconnect"
)

// TestProcedureNames pins the gRPC paths ArgoCD's repo-server calls. They derive from the proto package and service
// names in https://github.com/argoproj/argo-cd/blob/master/cmpserver/plugin/plugin.proto. Our own generated client
// uses the same constants as our server, so only this test notices if they drift from Argo's.
func TestProcedureNames(t *testing.T) {
	require.Equal(t, "/plugin.ConfigManagementPluginService/GenerateManifest", pluginconnect.ConfigManagementPluginServiceGenerateManifestProcedure)
	require.Equal(t, "/plugin.ConfigManagementPluginService/GetParametersAnnouncement", pluginconnect.ConfigManagementPluginServiceGetParametersAnnouncementProcedure)
	require.Equal(t, "/plugin.ConfigManagementPluginService/CheckPluginConfiguration", pluginconnect.ConfigManagementPluginServiceCheckPluginConfigurationProcedure)
}
