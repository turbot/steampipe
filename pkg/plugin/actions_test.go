package plugin

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/turbot/pipe-fittings/v2/plugin"
)

func TestInstallRef(t *testing.T) {
	const digest = "sha256:4652a1011f1062399a0e88becac8dbbf3a91320c232b8df98df000990e0f1c03"

	tests := map[string]struct {
		resolved plugin.ResolvedPluginVersion
		want     string
	}{
		"version":            {plugin.NewResolvedPluginVersion("turbot/chaos", "0.4.1", "0.4"), "turbot/chaos:0.4.1"},
		"latest":             {plugin.NewResolvedPluginVersion("turbot/chaos", "latest", "latest"), "turbot/chaos:latest"},
		"digest":             {plugin.NewResolvedPluginVersion("turbot/net", digest, digest), "turbot/net@" + digest},
		"digest, other repo": {plugin.NewResolvedPluginVersion("ghcr.io/acme/net", digest, digest), "ghcr.io/acme/net@" + digest},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, InstallRef(tc.resolved))
		})
	}
}
