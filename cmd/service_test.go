package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	psutils "github.com/shirou/gopsutil/process"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/db/db_local"
	"github.com/turbot/steampipe/v2/pkg/pluginmanager"
)

func TestParseServiceCmdline_EmptyCmdline(t *testing.T) {
	for _, cmdLine := range [][]string{nil, {}} {
		_, _, _, _, ok := parseServiceCmdline(42, cmdLine)
		if ok {
			t.Errorf("expected ok=false for empty command line %#v", cmdLine)
		}
	}
}

func TestParseServiceCmdline_TrailingPortFlag(t *testing.T) {
	cmdLine := []string{"/home/u/.steampipe/db/14.19.0/postgres/bin/postgres", "-c", "listen_addresses=localhost", "-p"}
	pid, _, port, listen, ok := parseServiceCmdline(42, cmdLine)
	if !ok {
		t.Fatal("expected ok=true for a readable command line")
	}
	if pid != "42" {
		t.Errorf("pid = %q, want 42", pid)
	}
	if port != "" {
		t.Errorf("port = %q, want empty", port)
	}
	if listen != db_local.ListenTypeLocal {
		t.Errorf("listen = %q, want %q", listen, db_local.ListenTypeLocal)
	}
}

func TestParseServiceCmdline_FullCmdline(t *testing.T) {
	cmdLine := []string{"/x/postgres", "-p", "9193", "-c", "listen_addresses=*"}
	_, _, port, listen, ok := parseServiceCmdline(7, cmdLine)
	if !ok || port != "9193" || listen != db_local.ListenTypeNetwork {
		t.Errorf("got port=%q listen=%q ok=%v", port, listen, ok)
	}
}

func exitedProcess(t *testing.T) *psutils.Process {
	t.Helper()
	c := exec.Command("sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	})
	p, err := psutils.NewProcess(int32(c.Process.Pid)) //nolint:gosec // a pid fits in int32
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Process.Kill()
	_ = c.Wait()
	return p
}

func TestGetServiceProcessDetails_ExitedProcess(t *testing.T) {
	_, _, _, _, ok := getServiceProcessDetails(exitedProcess(t))
	if ok {
		t.Error("expected ok=false for an exited process")
	}
}

func TestBuildServiceRows_KeepsProcessesAfterAnExitedOne(t *testing.T) {
	live, err := psutils.NewProcess(int32(os.Getpid())) //nolint:gosec // a pid fits in int32
	if err != nil {
		t.Fatal(err)
	}
	rows := buildServiceRows([]*psutils.Process{exitedProcess(t), live})
	if len(rows) != 1 || rows[0][0] != fmt.Sprintf("%d", live.Pid) {
		t.Errorf("rows = %v, want a single row for pid %d", rows, live.Pid)
	}
}

func TestBuildServiceRows_AllProcessesExited(t *testing.T) {
	rows := buildServiceRows([]*psutils.Process{exitedProcess(t)})
	if len(rows) != 0 {
		t.Errorf("rows = %v, want none", rows)
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()
	f()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestPrintStatus_NilDbStatePluginManagerRunning(t *testing.T) {
	out := captureStdout(t, func() {
		printStatus(context.Background(), nil, &pluginmanager.State{Running: true}, false)
	})
	if !strings.Contains(out, "plugin manager") || !strings.Contains(out, "steampipe service stop") {
		t.Errorf("output = %q, want a message that the plugin manager is still running and to run `steampipe service stop`", out)
	}
}

func TestPrintStatus_NilDbStatePluginManagerStopped(t *testing.T) {
	out := captureStdout(t, func() {
		printStatus(context.Background(), nil, &pluginmanager.State{Running: false}, false)
	})
	if !strings.Contains(out, "Service is not running") {
		t.Errorf("output = %q, want %q", out, "Service is not running")
	}
}

// `service stop` counts the clients of a service a session started, as it does for one `service start` started:
// the session that started it may have exited since, and it must not be reported as active.
func TestServiceKeptRunningMessage(t *testing.T) {
	pluginManagerOnly := &db_local.ClientCount{TotalClients: 1, PluginManagerClients: 1}
	oneClient := &db_local.ClientCount{TotalClients: 2, PluginManagerClients: 1, SteampipeClients: 1}
	thirdParty := &db_local.ClientCount{TotalClients: 1}

	tests := []struct {
		name    string
		invoker constants.Invoker
		counts  *db_local.ClientCount
		want    string // text the message holds; "" for none: the service may be stopped
	}{
		{"a query session that exited leaves nothing to keep it", constants.InvokerQuery, pluginManagerOnly, ""},
		{"no clients at all", constants.InvokerQuery, &db_local.ClientCount{}, ""},
		{"a query session that is connected", constants.InvokerQuery, oneClient, "exclusively for an active steampipe query session"},
		{"a third-party client of a query session's service is no active session", constants.InvokerQuery, thirdParty, "Cannot stop service since there are clients connected"},
		{"a started service with nobody connected", constants.InvokerService, pluginManagerOnly, ""},
		{"a started service with a client", constants.InvokerService, oneClient, "Cannot stop service since there are clients connected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := serviceKeptRunningMessage(tt.invoker, tt.counts)
			if tt.want == "" {
				if got != "" {
					t.Errorf("the service may be stopped, got %q", got)
				}
				return
			}
			if strings.Contains(tt.want, "Cannot stop") && strings.Contains(got, "active") {
				t.Errorf("no Steampipe session is connected, yet the message says one is active: %q", got)
			}
			if !strings.Contains(got, tt.want) || !strings.Contains(got, "steampipe service stop --force") {
				t.Errorf("want a message with %q and the way to force a stop, got %q", tt.want, got)
			}
		})
	}
}
