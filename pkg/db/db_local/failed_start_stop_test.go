package db_local

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	psutils "github.com/shirou/gopsutil/process"
)

// startFakePostgresCmd starts the fake postgres as a child of the test, the way startDB holds its postgres,
// with its socket in socketDir. It returns once the server's socket and lock file exist.
func startFakePostgresCmd(t *testing.T, socketDir string, port int, ignoreSignals bool) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake postgres is a re-exec of this test binary")
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testBinary, "-test.run=^TestFakePostgresServer$", "--", "-D", socketDir, "-p", strconv.Itoa(port)) //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), fakePostgresEnv+"=1", fakePostgresSocketDir+"="+socketDir)
	if ignoreSignals {
		cmd.Env = append(cmd.Env, fakePostgresIgnoreSignals+"=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	lockPath := filepath.Join(socketDir, ".s.PGSQL."+strconv.Itoa(port)+".lock")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(lockPath); err == nil {
			return cmd
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake postgres did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func staleSocketFiles(t *testing.T, socketDir string, port int) []string {
	t.Helper()
	var found []string
	for _, name := range []string{".s.PGSQL." + strconv.Itoa(port), ".s.PGSQL." + strconv.Itoa(port) + ".lock"} {
		if _, err := os.Lstat(filepath.Join(socketDir, name)); err == nil {
			found = append(found, name)
		}
	}
	return found
}

// a process we started is a zombie once it has exited, until it is waited for; that counts as gone
func processIsGone(t *testing.T, pid int) bool {
	t.Helper()
	p, err := psutils.NewProcess(int32(pid)) //nolint:gosec // G115: a pid from the test
	if err != nil {
		return true
	}
	status, err := p.Status()
	return err != nil || strings.HasPrefix(status, "Z")
}

// A start that fails once postgres is up stops postgres so that it removes its own socket and lock file.
func TestStopPostgresAfterFailedStart_LeavesNoSocketOrLockFile(t *testing.T) {
	socketDir := shortTempDir(t)
	const port = 9293
	cmd := startFakePostgresCmd(t, socketDir, port, false)
	if got := staleSocketFiles(t, socketDir, port); len(got) != 2 {
		t.Fatalf("test setup: expected the socket and the lock file, got %v", got)
	}

	stopPostgresAfterFailedStart(context.Background(), cmd)

	if got := staleSocketFiles(t, socketDir, port); len(got) != 0 {
		t.Errorf("a failed start must leave no socket or lock file, got %v", got)
	}
	if !processIsGone(t, cmd.Process.Pid) {
		t.Error("a failed start must leave no postgres process")
	}
}

// A postgres that ignores every stop signal is killed in the end: a failed start never leaves a process.
func TestStopPostgresAfterFailedStart_KillsAPostgresThatDoesNotStop(t *testing.T) {
	for _, w := range []*time.Duration{&smartShutdownWait, &fastShutdownWait, &immediateShutdownWait} {
		original := *w
		*w = 100 * time.Millisecond
		t.Cleanup(func() { *w = original })
	}
	socketDir := shortTempDir(t)
	cmd := startFakePostgresCmd(t, socketDir, 9293, true)

	stopPostgresAfterFailedStart(context.Background(), cmd)

	deadline := time.Now().Add(5 * time.Second)
	for !processIsGone(t, cmd.Process.Pid) {
		if time.Now().After(deadline) {
			t.Fatal("a failed start must leave no postgres process")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A start that failed before postgres was started has nothing to stop.
func TestStopPostgresAfterFailedStart_NothingStarted(t *testing.T) {
	stopPostgresAfterFailedStart(context.Background(), nil)
	stopPostgresAfterFailedStart(context.Background(), &exec.Cmd{})
}
