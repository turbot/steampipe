package db_local

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/turbot/pipe-fittings/v2/app_specific"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
)

// setLongInstallDir points the install directory at a path whose data directory makes a socket path
// longer than the OS allows.
func setLongInstallDir(t *testing.T) {
	t.Helper()
	originalInstallDir := app_specific.InstallDir
	t.Cleanup(func() { app_specific.InstallDir = originalInstallDir })
	app_specific.InstallDir = filepath.Join(t.TempDir(), strings.Repeat("x", maxSocketPathLength()), ".steampipe")
}

func TestSocketDirFor(t *testing.T) {
	t.Setenv(constants.EnvDatabaseSocketDir, "")
	if got := socketDirFor("/data"); got != "/data" {
		t.Errorf("with no %s the socket must stay in the data directory, got %s", constants.EnvDatabaseSocketDir, got)
	}

	t.Setenv(constants.EnvDatabaseSocketDir, "/run/user/1000/steampipe")
	if got := socketDirFor("/data"); got != "/run/user/1000/steampipe" {
		t.Errorf("got %s, want the directory %s names", got, constants.EnvDatabaseSocketDir)
	}

	// postgres would take a relative directory from its data directory, so it is made absolute first
	t.Setenv(constants.EnvDatabaseSocketDir, "sockets")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := socketDirFor("/data"), filepath.Join(cwd, "sockets"); got != want {
		t.Errorf("a relative directory must be taken from the working directory: got %s, want %s", got, want)
	}
}

func TestPostgresSocketArgs_SocketDirFromEnvStartsALongInstall(t *testing.T) {
	setLongInstallDir(t)
	if err := checkSocketPathLength(filepaths.GetDataLocation(), 65535); !errors.Is(err, errSocketPathTooLong) {
		t.Fatalf("test setup: the socket path in the data directory must be too long, got %v", err)
	}

	// missing: the start makes it, private
	socketDir := filepath.Join(shortTempDir(t), "socket")
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)

	if err := checkSocketPathLength(filepaths.GetDataLocation(), 65535); err != nil {
		t.Errorf("the length that counts is the socket directory's: %v", err)
	}
	got, err := postgresSocketArgs(filepaths.GetDataLocation(), 9193)
	if err != nil {
		t.Fatal(err)
	}
	want := `unix_socket_directories="` + socketDir + `"`
	if !strings.Contains(strings.Join(got, " "), want) {
		t.Errorf("got %v, want %s", got, want)
	}
	info, err := os.Lstat(socketDir)
	if err != nil {
		t.Fatalf("the socket directory must be made: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Errorf("the socket directory must be a private directory, got %v", info.Mode())
	}
}

func TestCreateCmd_SocketDirFromEnv(t *testing.T) {
	setLongInstallDir(t)
	socketDir := shortTempDir(t)
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)

	cmd, err := createCmd(context.Background(), 9193, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(cmd.Args, " "); !strings.Contains(args, `unix_socket_directories="`+socketDir+`"`) {
		t.Errorf("service start must put the socket in %s: %s", socketDir, args)
	}
}

func TestPrepareSocketDir_RefusesADirectoryAnotherUserCanWriteTo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	base := shortTempDir(t)
	mkdir := func(name string, mode os.FileMode) string {
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		// chmod, as the umask narrows the mode of Mkdir
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	for _, tc := range []struct {
		name string
		dir  string
		want string
	}{
		{"its group can write to it", mkdir("group", 0770), "other users can write"},
		{"others can write to it", mkdir("others", 0703), "other users can write"},
		{"anyone can write to it, as /tmp", mkdir("sticky", 0o1777|os.ModeSticky), "other users can write"},
	} {
		if err := prepareSocketDir(tc.dir); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), constants.EnvDatabaseSocketDir) {
			t.Errorf("%s: want an error naming %s that says %q, got %v", tc.name, constants.EnvDatabaseSocketDir, tc.want, err)
		}
	}

	// a link can be pointed somewhere else after the check
	link := filepath.Join(base, "link")
	if err := os.Symlink(mkdir("target", 0700), link); err != nil {
		t.Fatal(err)
	}
	if err := prepareSocketDir(link); err == nil || !strings.Contains(err.Error(), "is a link") {
		t.Errorf("a link must be refused, got %v", err)
	}

	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareSocketDir(file); err == nil {
		t.Error("a file must be refused")
	}

	// others reading the directory cannot replace the socket, which is 0700 itself
	if err := prepareSocketDir(mkdir("readable", 0755)); err != nil {
		t.Errorf("a directory only its owner can write to must be accepted: %v", err)
	}
}

func TestPostgresSocketArgs_RefusesAnUnsafeSocketDir(t *testing.T) {
	socketDir := filepath.Join(shortTempDir(t), "socket")
	if err := os.Mkdir(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(socketDir, 0777); err != nil {
		t.Fatal(err)
	}
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)
	if got, err := postgresSocketArgs("/data", 9193); err == nil {
		t.Errorf("postgres must not start with its socket where another user can write, got %v", got)
	}
}

func TestSocketPathLengthError_SaysWhatToShorten(t *testing.T) {
	setLongInstallDir(t)

	// the socket in the data directory: move the install directory with its data, or set the variable
	t.Setenv(constants.EnvDatabaseSocketDir, "")
	err := checkSocketPathLength(filepaths.GetDataLocation(), 9193)
	if err == nil {
		t.Fatal("test setup: the socket path must be too long")
	}
	for _, want := range []string{"Move " + app_specific.InstallDir + " to a shorter path and set " + constants.EnvInstallDir + " to it", "or set " + constants.EnvDatabaseSocketDir} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error must say %q: %v", want, err)
		}
	}
	if want := "the install directory is moved, or " + constants.EnvDatabaseSocketDir + " is set"; socketPathFixed() != want {
		t.Errorf("got %q, want %q", socketPathFixed(), want)
	}

	// the socket in a directory from the variable: only that directory is too long
	t.Setenv(constants.EnvDatabaseSocketDir, "/"+strings.Repeat("s", maxSocketPathLength()))
	err = checkSocketPathLength(filepaths.GetDataLocation(), 9193)
	if err == nil {
		t.Fatal("a socket directory that makes the path too long must be refused")
	}
	if !strings.Contains(err.Error(), "Set "+constants.EnvDatabaseSocketDir+" to a shorter directory") || strings.Contains(err.Error(), "Move ") {
		t.Errorf("the error must only say to shorten %s: %v", constants.EnvDatabaseSocketDir, err)
	}
}

func TestRunningDBInstanceInfo_RecordsSocketDir(t *testing.T) {
	originalInstallDir := app_specific.InstallDir
	t.Cleanup(func() { app_specific.InstallDir = originalInstallDir })
	app_specific.InstallDir = filepath.Join(t.TempDir(), ".steampipe")

	t.Setenv(constants.EnvDatabaseSocketDir, "")
	info := newRunningDBInstanceInfo(&exec.Cmd{Process: &os.Process{Pid: 1234}}, []string{"localhost"}, 9193, "steampipe", "password", constants.InvokerService)
	if info.rootSocketDir() != filepaths.GetDataLocation() {
		t.Errorf("with no %s the socket is in the data directory, got %s", constants.EnvDatabaseSocketDir, info.rootSocketDir())
	}

	socketDir := shortTempDir(t)
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)
	info = newRunningDBInstanceInfo(&exec.Cmd{Process: &os.Process{Pid: 1234}}, []string{"localhost"}, 9193, "steampipe", "password", constants.InvokerService)
	if err := info.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadRunningInstanceInfo()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.rootSocketDir() != socketDir {
		t.Errorf("the state file must record the socket directory %s, got %s", socketDir, loaded.rootSocketDir())
	}

	// a service started by a version that did not record it
	if got := (&RunningDBInstanceInfo{}).rootSocketDir(); got != filepaths.GetDataLocation() {
		t.Errorf("with no recorded directory the socket is in the data directory, got %s", got)
	}
}

// A CLI started without the variable, such as `steampipe service stop` from another shell, still reaches the
// socket of a service started with it: root takes the directory from the state file.
func TestRootConnection_UsesTheRecordedSocketDir(t *testing.T) {
	originalInstallDir := app_specific.InstallDir
	originalAppName := app_specific.AppName
	t.Cleanup(func() {
		app_specific.InstallDir = originalInstallDir
		app_specific.AppName = originalAppName
	})
	// service state only takes a pid that runs as a steampipe database
	app_specific.AppName = "steampipe"
	app_specific.InstallDir = filepath.Join(t.TempDir(), ".steampipe")

	socketDir := shortTempDir(t)
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)
	pid := startFakeDatabase(t)
	info := newRunningDBInstanceInfo(&exec.Cmd{Process: &os.Process{Pid: pid}}, []string{"localhost"}, 9193, "steampipe", "password", constants.InvokerService)
	if err := info.Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootSocketPath(socketDir, 9193), nil, 0600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(constants.EnvDatabaseSocketDir, "")
	_, got, err := localConnectionString(&CreateDbOptions{Username: constants.DatabaseSuperUser})
	if err != nil {
		t.Fatalf("root must find the socket in the recorded directory: %v", err)
	}
	if got.rootSocketDir() != socketDir {
		t.Errorf("root must connect through %s, got %s", socketDir, got.rootSocketDir())
	}
}

func TestBackupAndRestoreConnectThroughTheSocketDirFromEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the recorders are shell scripts")
	}
	originalInstallDir := app_specific.InstallDir
	t.Cleanup(func() { app_specific.InstallDir = originalInstallDir })
	app_specific.InstallDir = filepath.Join(t.TempDir(), ".steampipe")
	socketDir := shortTempDir(t)
	t.Setenv(constants.EnvDatabaseSocketDir, socketDir)

	// the old server of an upgrade gets the socket directory too
	dumpArgs := writeArgsRecorder(t, filepaths.PgDumpBinaryExecutablePath())
	if err := takeBackup(context.Background(), &pgRunningInfo{dataDir: filepath.Join(t.TempDir(), "14.19.0", "data"), port: 9876, dbName: "steampipe"}); err != nil {
		t.Fatal(err)
	}
	if got := recordedHost(t, dumpArgs); got != socketDir {
		t.Errorf("pg_dump must connect through %s, got %s", socketDir, got)
	}

	// the new service: the directory it recorded at its start
	restoreArgs := writeArgsRecorder(t, filepaths.PgRestoreBinaryExecutablePath())
	if err := runRestoreUsingList(context.Background(), &RunningDBInstanceInfo{Port: 9193, Database: "steampipe", SocketDir: socketDir}, "list"); err != nil {
		t.Fatal(err)
	}
	if got := recordedHost(t, restoreArgs); got != socketDir {
		t.Errorf("pg_restore must connect through %s, got %s", socketDir, got)
	}
}

// A logout can remove $XDG_RUNTIME_DIR, and with it the socket of a service that is still running
func TestCheckRootSocket_SaysTheSocketIsGoneFromTheRecordedDir(t *testing.T) {
	originalInstallDir := app_specific.InstallDir
	t.Cleanup(func() { app_specific.InstallDir = originalInstallDir })
	app_specific.InstallDir = filepath.Join(shortTempDir(t), ".steampipe")

	socketDir := filepath.Join(shortTempDir(t), "gone")
	err := (&RunningDBInstanceInfo{Port: 9193, SocketDir: socketDir}).checkRootSocket()
	if !errors.Is(err, errRootSocketGone) || errors.Is(err, errStartedByOlderVersion) {
		t.Fatalf("a missing socket in the recorded directory was removed, the service is not an older version's: %v", err)
	}
	if !strings.Contains(err.Error(), rootSocketPath(socketDir, 9193)) || !strings.Contains(err.Error(), "steampipe service stop") {
		t.Errorf("the error must name the missing socket and say what to do: %v", err)
	}
	if !rootCannotReach(err) {
		t.Error("service stop must still count the clients as the steampipe user")
	}

	// no recorded directory: a version without one started the service
	if err := (&RunningDBInstanceInfo{Port: 9193}).checkRootSocket(); !errors.Is(err, errStartedByOlderVersion) {
		t.Errorf("want the older version error, got %v", err)
	}

	// the socket is there
	if err := os.MkdirAll(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rootSocketPath(socketDir, 9193), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := (&RunningDBInstanceInfo{Port: 9193, SocketDir: socketDir}).checkRootSocket(); err != nil {
		t.Errorf("root must connect to a socket in the recorded directory: %v", err)
	}
}
