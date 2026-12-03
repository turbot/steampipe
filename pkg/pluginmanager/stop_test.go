package pluginmanager

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/go-plugin"
	psutils "github.com/shirou/gopsutil/process"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
	pb "github.com/turbot/steampipe/v2/pkg/pluginmanager_service/grpc/proto"
	pluginshared "github.com/turbot/steampipe/v2/pkg/pluginmanager_service/grpc/shared"
)

// fakePluginManagerEnv makes the test binary run as a stand-in plugin manager process (see TestFakePluginManagerProcess)
const fakePluginManagerEnv = "STEAMPIPE_TEST_FAKE_PLUGIN_MANAGER"

// fakePluginManagerStubbornEnv makes the stand-in plugin manager keep running when its client shuts it down
const fakePluginManagerStubbornEnv = "STEAMPIPE_TEST_FAKE_PLUGIN_MANAGER_STUBBORN"

// fakePluginManager is the plugin manager the stand-in process serves: it only has to answer Shutdown
type fakePluginManager struct{}

func (fakePluginManager) Get(*pb.GetRequest) (*pb.GetResponse, error) { return &pb.GetResponse{}, nil }
func (fakePluginManager) RefreshConnections(*pb.RefreshConnectionsRequest) (*pb.RefreshConnectionsResponse, error) {
	return &pb.RefreshConnectionsResponse{}, nil
}
func (fakePluginManager) Shutdown(*pb.ShutdownRequest) (*pb.ShutdownResponse, error) {
	return &pb.ShutdownResponse{}, nil
}

// TestFakePluginManagerProcess is not a test: run as a child of the tests below, it serves a plugin manager over
// gRPC, as the plugin-manager command does, and exits when its client shuts it down
func TestFakePluginManagerProcess(t *testing.T) {
	if os.Getenv(fakePluginManagerEnv) != "1" {
		t.Skip("only run as the stand-in plugin manager process")
	}
	config := &plugin.ServeConfig{
		HandshakeConfig: pluginshared.Handshake,
		Plugins: map[string]plugin.Plugin{
			pluginshared.PluginName: &pluginshared.PluginManagerPlugin{Impl: fakePluginManager{}},
		},
		GRPCServer: plugin.DefaultGRPCServer,
	}
	if os.Getenv(fakePluginManagerStubbornEnv) != "1" {
		plugin.Serve(config)
		return
	}

	// in test mode Serve does not exit the process when it is shut down, and prints no address: print it as
	// go-plugin's handshake line does, then carry on running after the shutdown
	reattachCh := make(chan *plugin.ReattachConfig, 1)
	closeCh := make(chan struct{})
	config.Test = &plugin.ServeTestConfig{Context: context.Background(), ReattachConfigCh: reattachCh, CloseCh: closeCh}
	go plugin.Serve(config)
	reattach := <-reattachCh
	handshake := strings.Join([]string{"1", strconv.Itoa(reattach.ProtocolVersion), reattach.Addr.Network(), reattach.Addr.String(), string(reattach.Protocol)}, "|")
	_, _ = os.Stdout.WriteString(handshake + "\n")
	<-closeCh
	time.Sleep(time.Minute)
}

// startFakePluginManager starts the stand-in plugin manager process and returns its state, as the real
// plugin manager's would be saved. Nothing waits for the process unless reap is set, so once it has exited it stays a
// zombie, as a plugin manager does when PID 1 of its container does not reap orphans.
func startFakePluginManager(t *testing.T, reap, stubborn bool) (*State, *exec.Cmd) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestFakePluginManagerProcess$") //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(),
		fakePluginManagerEnv+"=1",
		pluginshared.Handshake.MagicCookieKey+"="+pluginshared.Handshake.MagicCookieValue)
	if stubborn {
		cmd.Env = append(cmd.Env, fakePluginManagerStubbornEnv+"=1")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// the one Wait, started now when the process is reaped as soon as it exits, else when the test is done
	waited := make(chan struct{})
	wait := func() {
		_ = cmd.Wait()
		close(waited)
	}
	if reap {
		// an init process: it reaps the plugin manager as soon as it exits
		go wait()
	}
	t.Cleanup(func() {
		// make sure nothing is left running, and release the zombie
		_ = cmd.Process.Kill()
		if !reap {
			go wait()
		}
		<-waited
	})

	// the process prints its address as go-plugin's handshake: core version|app version|network|address|protocol
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(stdout).ReadString('\n')
		line <- s
	}()
	var handshake string
	select {
	case handshake = <-line:
	case <-time.After(30 * time.Second):
		t.Fatal("the stand-in plugin manager did not start")
	}
	parts := strings.Split(strings.TrimSpace(handshake), "|")
	if len(parts) < 5 {
		t.Fatalf("unexpected handshake from the stand-in plugin manager: %q", handshake)
	}
	appVersion, _ := strconv.Atoi(parts[1])
	var addr net.Addr
	if parts[2] == "unix" {
		addr, err = net.ResolveUnixAddr("unix", parts[3])
	} else {
		addr, err = net.ResolveTCPAddr("tcp", parts[3])
	}
	if err != nil {
		t.Fatal(err)
	}

	return NewState(os.Args[0], &plugin.ReattachConfig{
		Protocol:        plugin.Protocol(parts[4]),
		ProtocolVersion: appVersion,
		Addr:            addr,
		Pid:             cmd.Process.Pid,
	}), cmd
}

func useTestInstallDir(t *testing.T) {
	t.Helper()
	previous := app_specific.InstallDir
	app_specific.InstallDir = t.TempDir()
	t.Cleanup(func() { app_specific.InstallDir = previous })
}

// stopReturns runs stop and fails the test if it has not returned within the time a service stop is allowed
func stopReturns(t *testing.T, state *State) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- stop(state) }()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("stop did not return within 15 seconds")
		return nil
	}
}

// the plugin manager has exited but nothing reaps it: it stays a zombie, and stop must still return
func TestStop_PluginManagerThatBecomesAZombie(t *testing.T) {
	useTestInstallDir(t)
	state, cmd := startFakePluginManager(t, false, false)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	if err := stopReturns(t, state); err != nil {
		t.Fatalf("stop failed: %s", err)
	}

	// the process really is a zombie: the case this test is about
	p, err := psutils.NewProcess(int32(cmd.Process.Pid)) //nolint:gosec // a pid is 32 bit
	if err != nil {
		t.Fatalf("expected the plugin manager to be a zombie, but it is gone: %s", err)
	}
	if status, _ := p.Status(); status != "Z" {
		t.Fatalf("expected the plugin manager to be a zombie, its status is %q", status)
	}
	if _, err := os.Stat(filepaths.PluginManagerStateFilePath()); !os.IsNotExist(err) {
		t.Errorf("expected the plugin manager state file to be deleted, stat returned %v", err)
	}
}

// with an init process the plugin manager is reaped: stop completes as before
func TestStop_PluginManagerThatIsReaped(t *testing.T) {
	useTestInstallDir(t)
	state, cmd := startFakePluginManager(t, true, false)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	if err := stopReturns(t, state); err != nil {
		t.Fatalf("stop failed: %s", err)
	}

	// stop returns once the process has exited, which can be just before the init process reaps it
	deadline := time.Now().Add(10 * time.Second)
	for cmd.Process.Signal(syscall.Signal(0)) == nil {
		if time.Now().After(deadline) {
			t.Fatal("expected the plugin manager process to be gone")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepaths.PluginManagerStateFilePath()); !os.IsNotExist(err) {
		t.Errorf("expected the plugin manager state file to be deleted, stat returned %v", err)
	}
}

// a plugin manager that does not exit when it is shut down is killed, and stop still returns
func TestStop_PluginManagerThatDoesNotExit(t *testing.T) {
	useTestInstallDir(t)
	state, cmd := startFakePluginManager(t, true, true)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	if err := stopReturns(t, state); err != nil {
		t.Fatalf("stop failed: %s", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for cmd.Process.Signal(syscall.Signal(0)) == nil {
		if time.Now().After(deadline) {
			t.Fatal("expected the plugin manager that did not exit to have been killed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(filepaths.PluginManagerStateFilePath()); !os.IsNotExist(err) {
		t.Errorf("expected the plugin manager state file to be deleted, stat returned %v", err)
	}
}
