package db_local

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fatih/color"
	"github.com/hashicorp/go-plugin"
	"github.com/jackc/pgx/v5/pgproto3"
	psutils "github.com/shirou/gopsutil/process"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
	"github.com/turbot/steampipe/v2/pkg/pluginmanager"
)

// captureWarnings returns what is written where Steampipe prints warnings and errors
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	original := color.Error
	color.Error = &out                           //nolint:reassign // the only way to read what ShowWarning prints
	t.Cleanup(func() { color.Error = original }) //nolint:reassign // puts it back
	return &out
}

// useTempInstallDir points Steampipe's install directory at a new, short, empty one
func useTempInstallDir(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in processes are re-execs of this test binary")
	}
	originalInstallDir := app_specific.InstallDir
	originalAppName := app_specific.AppName
	t.Cleanup(func() {
		app_specific.InstallDir = originalInstallDir
		app_specific.AppName = originalAppName
	})
	app_specific.InstallDir = filepath.Join(shortTempDir(t), ".steampipe")
	app_specific.AppName = "steampipe"
}

// startServiceWithRootSocket is startOlderVersionService with a socket in the data directory, so that root can
// connect to count the clients. serve answers each connection to it.
func startServiceWithRootSocket(t *testing.T, invoker constants.Invoker, serve func(net.Conn)) (exited <-chan struct{}) {
	t.Helper()
	exited, _ = startOlderVersionService(t, invoker)
	state, err := GetState()
	if err != nil || state == nil {
		t.Fatalf("the stand-in service has no state: %v", err)
	}
	l, err := net.Listen("unix", rootSocketPath(filepaths.GetDataLocation(), state.Port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				serve(conn)
			}()
		}
	}()
	return exited
}

// dropConnection is a service whose login is denied or whose connection is cut: the client cannot count.
func dropConnection(net.Conn) {}

// answerClientCount answers the query that counts the clients with one row for each (application name, count) pair.
func answerClientCount(rows map[string]int) func(net.Conn) {
	return func(conn net.Conn) {
		backend := pgproto3.NewBackend(conn, conn)
		if _, err := backend.ReceiveStartupMessage(); err != nil {
			return
		}
		send := func(msgs ...pgproto3.BackendMessage) {
			for _, m := range msgs {
				backend.Send(m)
			}
			_ = backend.Flush()
		}
		send(&pgproto3.AuthenticationOk{}, &pgproto3.ReadyForQuery{TxStatus: 'I'})

		fields := []pgproto3.FieldDescription{
			{Name: []byte("application_name"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("count"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1},
		}
		var formats []int16
		for {
			msg, err := backend.Receive()
			if err != nil {
				return
			}
			switch m := msg.(type) {
			case *pgproto3.Query:
				send(&pgproto3.EmptyQueryResponse{}, &pgproto3.ReadyForQuery{TxStatus: 'I'})
			case *pgproto3.Parse:
				send(&pgproto3.ParseComplete{})
			case *pgproto3.Describe:
				if m.ObjectType == 'S' {
					send(&pgproto3.ParameterDescription{ParameterOIDs: []uint32{25, 25}})
				}
				send(&pgproto3.RowDescription{Fields: fields})
			case *pgproto3.Bind:
				formats = append([]int16(nil), m.ResultFormatCodes...)
				send(&pgproto3.BindComplete{})
			case *pgproto3.Execute:
				for appName, count := range rows {
					countValue := []byte(strconv.Itoa(count))
					if resultFormat(formats, 1) == 1 {
						countValue = binary.BigEndian.AppendUint64(nil, uint64(count)) //nolint:gosec // G115: a small test count
					}
					backend.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(appName), countValue}})
				}
				send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT " + strconv.Itoa(len(rows)))})
			case *pgproto3.Sync:
				send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			case *pgproto3.Terminate:
				return
			}
		}
	}
}

// resultFormat is the format (0 text, 1 binary) a Bind asked for column i
func resultFormat(codes []int16, i int) int16 {
	switch {
	case len(codes) == 1:
		return codes[0]
	case i < len(codes):
		return codes[i]
	}
	return 0
}

func waitForExit(exited <-chan struct{}, wait time.Duration) bool {
	select {
	case <-exited:
		return true
	case <-time.After(wait):
		return false
	}
}

// A session that cannot count the others, whatever the reason, leaves the service to the next session to exit,
// and says so once.
func TestShutdownService_LeavesTheServiceRunningWhenTheClientsCannotBeCounted(t *testing.T) {
	warnings := captureWarnings(t)
	exited := startServiceWithRootSocket(t, constants.InvokerQuery, dropConnection)

	ShutdownService(context.Background(), constants.InvokerQuery)

	if waitForExit(exited, 500*time.Millisecond) {
		t.Error("a service whose clients cannot be counted must not be stopped: another session may be using it")
	}
	out := warnings.String()
	if n := strings.Count(out, "Warning"); n != 1 {
		t.Errorf("want one warning, got %d: %q", n, out)
	}
	if !strings.Contains(out, "steampipe service stop --force") {
		t.Errorf("the warning must say how to stop the service, got %q", out)
	}
}

func TestShutdownService_WarnsOnceWhenAServiceAnOlderVersionStartedCannotBeCounted(t *testing.T) {
	warnings := captureWarnings(t)
	exited, _ := startOlderVersionService(t, constants.InvokerQuery)

	ShutdownService(context.Background(), constants.InvokerQuery)

	if waitForExit(exited, 500*time.Millisecond) {
		t.Error("a service whose clients cannot be counted must not be stopped")
	}
	if n := strings.Count(warnings.String(), "Warning"); n != 1 {
		t.Errorf("want one warning, got %d: %q", n, warnings.String())
	}
}

func TestShutdownService_StopsTheServiceWhenNoOtherSessionIsConnected(t *testing.T) {
	warnings := captureWarnings(t)
	// the plugin manager is not a session, and neither is a third-party tool
	exited := startServiceWithRootSocket(t, constants.InvokerQuery, answerClientCount(map[string]int{
		constants.ServiceConnectionAppNamePrefix + "_plugin_manager": 1,
		"psql": 1,
	}))

	ShutdownService(context.Background(), constants.InvokerQuery)

	if !waitForExit(exited, 10*time.Second) {
		t.Error("the last session to exit must stop the service")
	}
	if out := warnings.String(); strings.Contains(out, "Warning") {
		t.Errorf("a count that works warns of nothing, got %q", out)
	}
}

func TestShutdownService_LeavesTheServiceRunningWhileAnotherSessionIsConnected(t *testing.T) {
	warnings := captureWarnings(t)
	exited := startServiceWithRootSocket(t, constants.InvokerQuery, answerClientCount(map[string]int{
		constants.ClientConnectionAppNamePrefix + "_query": 2,
	}))

	ShutdownService(context.Background(), constants.InvokerQuery)

	if waitForExit(exited, 500*time.Millisecond) {
		t.Error("the service must keep running while another session is connected")
	}
	if out := warnings.String(); strings.Contains(out, "Warning") {
		t.Errorf("another session is no failure to warn of, got %q", out)
	}
}

// A forced stop that cannot stop a database process names it, and says it did not stop.
func TestStopServices_ForceNamesTheProcessItCouldNotStop(t *testing.T) {
	useTempInstallDir(t)
	for _, wait := range []*time.Duration{&smartShutdownWait, &fastShutdownWait, &immediateShutdownWait} {
		original := *wait
		*wait = 100 * time.Millisecond
		t.Cleanup(func() { *wait = original })
	}
	readyFile := filepath.Join(shortTempDir(t), "ready")
	t.Setenv(fakePostgresIgnoreSignals, "1")
	t.Setenv(fakePostgresReadyFile, readyFile)
	postgres, _ := startFakeSteampipePostgres(t, filepath.Join(shortTempDir(t), "data"))
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stand-in database never started ignoring the signals that stop it")
		}
		time.Sleep(5 * time.Millisecond)
	}
	useFakeProcessList(t, postgres)

	status, err := StopServices(context.Background(), true, constants.InvokerService)

	if status != ServiceStopTimedOut {
		t.Errorf("a database process that did not stop is a timed-out stop, got status %d", status)
	}
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(int(postgres.Pid))) {
		t.Errorf("the error must name process %d, got %v", postgres.Pid, err)
	}
}

// startUnresponsivePluginManager records a plugin manager process that is stopped (SIGSTOP), so it answers nobody,
// in the plugin manager's state file. The returned channel closes when the process exits.
func startUnresponsivePluginManager(t *testing.T) (exited <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFakePluginManagerProcess$", "plugin-manager") //nolint:gosec // G204: os.Args[0] is this test binary, re-run with fixed arguments
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	process := &psutils.Process{Pid: int32(cmd.Process.Pid)} //nolint:gosec // G115: test child PID
	deadline := time.Now().Add(10 * time.Second)
	var exe string
	for {
		cmdline, cmdErr := process.Cmdline()
		var exeErr error
		exe, exeErr = process.Exe()
		if cmdErr == nil && exeErr == nil && strings.Contains(cmdline, "plugin-manager") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stand-in plugin manager never showed its command line, last read %q (%v, %v)", cmdline, cmdErr, exeErr)
		}
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// nothing listens here: connecting to the plugin manager fails
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr()
	_ = l.Close()
	state := pluginmanager.NewState(exe, &plugin.ReattachConfig{Protocol: plugin.ProtocolGRPC, ProtocolVersion: 1, Addr: addr, Pid: cmd.Process.Pid})
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	return done
}

// TestFakePluginManagerProcess is the stand-in plugin manager that startUnresponsivePluginManager starts.
func TestFakePluginManagerProcess(t *testing.T) {
	isFake := false
	for _, arg := range os.Args {
		isFake = isFake || arg == "plugin-manager"
	}
	if !isFake {
		t.Skip("only runs as a child process")
	}
	time.Sleep(time.Minute)
}

// `service stop --force` is the way out of a plugin manager that does not answer: it stops it, and the service.
func TestStopServices_ForceStopsAPluginManagerThatDoesNotAnswer(t *testing.T) {
	useTempInstallDir(t)
	exited := startUnresponsivePluginManager(t)
	useFakeProcessList(t)

	_, err := StopServices(context.Background(), true, constants.InvokerService)

	if err != nil {
		t.Errorf("a forced stop must stop a plugin manager that does not answer, got %v", err)
	}
	if !waitForExit(exited, 10*time.Second) {
		t.Error("the plugin manager was left running")
	}
	if _, statErr := os.Stat(filepaths.PluginManagerStateFilePath()); statErr == nil {
		t.Error("the plugin manager's state file was left behind")
	}
}

// A stop that is not forced leaves a plugin manager that does not answer to the forced one.
func TestStopServices_NotForcedDoesNotKillAPluginManagerThatDoesNotAnswer(t *testing.T) {
	useTempInstallDir(t)
	exited := startUnresponsivePluginManager(t)
	useFakeProcessList(t)

	_, err := StopServices(context.Background(), false, constants.InvokerService)

	if err == nil {
		t.Error("a plugin manager that does not answer is a failure to stop it")
	}
	if waitForExit(exited, 300*time.Millisecond) {
		t.Error("only a forced stop kills a plugin manager that does not answer")
	}
}
