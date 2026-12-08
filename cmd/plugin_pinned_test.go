package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	putils "github.com/turbot/pipe-fittings/v2/ociinstaller"
	"github.com/turbot/pipe-fittings/v2/versionfile"
)

const pinnedTestDigest = "sha256:4652a1011f1062399a0e88becac8dbbf3a91320c232b8df98df000990e0f1c03"

// the plugin update command asks the update server only about plugins which are not pinned by digest,
// and says why it did not update a pinned one
func TestSplitPinnedPlugins(t *testing.T) {
	oldDisplay, oldActual := app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL
	app_specific.DefaultImageRepoDisplayURL = "hub.steampipe.io"
	app_specific.DefaultImageRepoActualURL = "ghcr.io/turbot/steampipe"
	t.Cleanup(func() {
		app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL = oldDisplay, oldActual
	})

	pinned := &versionfile.InstalledVersion{Name: "hub.steampipe.io/plugins/turbot/net@sha256-" + pinnedTestDigest[len("sha256:"):], Version: "1.2.0"}
	latest := &versionfile.InstalledVersion{Name: "hub.steampipe.io/plugins/turbot/aws@latest", Version: "1.0.0"}
	versioned := &versionfile.InstalledVersion{Name: "hub.steampipe.io/plugins/turbot/chaos@0.4.0", Version: "0.4.0"}

	t.Run("a pinned plugin is reported, not checked", func(t *testing.T) {
		toCheck, reports := splitPinnedPlugins([]*versionfile.InstalledVersion{pinned, latest, versioned})

		assert.Equal(t, []*versionfile.InstalledVersion{latest, versioned}, toCheck)
		if assert.Len(t, reports, 1) {
			assert.True(t, reports[0].Skipped)
			assert.True(t, reports[0].IsUpdateReport)
			assert.Equal(t, pluginPinnedByDigestMessage, reports[0].SkipReason)
			assert.Equal(t, "net@sha256-"+pinnedTestDigest[len("sha256:"):], reports[0].Plugin)
		}
	})

	t.Run("only pinned plugins leave nothing to check", func(t *testing.T) {
		toCheck, reports := splitPinnedPlugins([]*versionfile.InstalledVersion{pinned})

		assert.Empty(t, toCheck)
		assert.Len(t, reports, 1)
	})

	t.Run("plugins which are not pinned are all checked", func(t *testing.T) {
		toCheck, reports := splitPinnedPlugins([]*versionfile.InstalledVersion{latest, versioned})

		assert.Equal(t, []*versionfile.InstalledVersion{latest, versioned}, toCheck)
		assert.Empty(t, reports)
	})
}

// updating a plugin by name works for one from the Hub, and for one pinned by digest from any registry
func TestCanReportUpdate(t *testing.T) {
	oldDisplay, oldActual := app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL
	app_specific.DefaultImageRepoDisplayURL = "hub.steampipe.io"
	app_specific.DefaultImageRepoActualURL = "ghcr.io/turbot/steampipe"
	t.Cleanup(func() {
		app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL = oldDisplay, oldActual
	})

	tests := map[string]bool{
		"aws":                     true,
		"turbot/aws@1.0.0":        true,
		"net@" + pinnedTestDigest: true,
		"ghcr.io/acme/plugins/net@" + pinnedTestDigest: true,
		"ghcr.io/acme/plugins/net@1.0.0":               false,
		"ghcr.io/acme/plugins/net":                     false,
	}
	for ref, want := range tests {
		t.Run(ref, func(t *testing.T) {
			assert.Equal(t, want, canReportUpdate(putils.NewImageRef(ref)))
		})
	}
}
