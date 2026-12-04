package task

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/stretchr/testify/assert"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	"github.com/turbot/pipe-fittings/v2/plugin"
	"github.com/turbot/pipe-fittings/v2/versionfile"
)

// the background update check never asks the Hub about a plugin pinned by digest
func TestBackgroundPluginCheckLeavesPinnedPluginsOut(t *testing.T) {
	// every https request goes through a proxy which counts the attempt and refuses it
	var attempts atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	oldInstallDir, oldDisplay, oldActual, oldVersion := app_specific.InstallDir, app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL, app_specific.AppVersion
	app_specific.InstallDir = t.TempDir()
	app_specific.DefaultImageRepoDisplayURL = "hub.steampipe.io"
	app_specific.DefaultImageRepoActualURL = "ghcr.io/turbot/steampipe"
	app_specific.AppVersion = semver.MustParse("1.0.0")
	t.Cleanup(func() {
		app_specific.InstallDir, app_specific.DefaultImageRepoDisplayURL, app_specific.DefaultImageRepoActualURL, app_specific.AppVersion = oldInstallDir, oldDisplay, oldActual, oldVersion
	})

	pinned := &versionfile.InstalledVersion{
		Name:    "hub.steampipe.io/plugins/turbot/net@sha256-4652a1011f1062399a0e88becac8dbbf3a91320c232b8df98df000990e0f1c03",
		Version: "1.2.0",
	}
	latest := &versionfile.InstalledVersion{Name: "hub.steampipe.io/plugins/turbot/aws@latest", Version: "1.0.0"}

	// check runs the background check over the plugins, which are recorded in versions.json as an install would
	check := func(t *testing.T, installed ...*versionfile.InstalledVersion) int64 {
		t.Helper()
		versions := map[string]*versionfile.InstalledVersion{}
		for _, p := range installed {
			versions[p.Name] = p
		}
		file, err := versionfile.LoadPluginVersionFile(context.Background())
		if !assert.NoError(t, err) {
			return -1
		}
		file.Plugins = versions
		if !assert.NoError(t, file.Save()) {
			return -1
		}
		before := attempts.Load()
		_ = plugin.GetAllUpdateReport(context.Background(), "test-installation", versions)
		return attempts.Load() - before
	}

	// the control: a plugin which is not pinned is asked about, so the proxy sees the check
	assert.NotZero(t, check(t, latest), "the control check never reached the Hub")
	// a pinned plugin is not
	assert.Zero(t, check(t, pinned), "the Hub was asked about a pinned plugin")
}
