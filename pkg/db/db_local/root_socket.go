package db_local

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/viper"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	pconstants "github.com/turbot/pipe-fittings/v2/constants"
	"github.com/turbot/steampipe/v2/pkg/constants"
)

// errStartedByOlderVersion is returned for a root connection to a running service that has no socket
// in its socket directory: earlier versions of Steampipe put the socket in /tmp, and allowed root over TCP.
var errStartedByOlderVersion = errors.New("the running service was started by an older version of Steampipe")

// errRootSocketGone is returned for a root connection to a running service whose state file records its socket
// directory, when the socket is not there: something removed it while the service ran, such as a logout that
// removes $XDG_RUNTIME_DIR. The version that started the service is not the cause.
var errRootSocketGone = errors.New("the socket of the running service is gone")

// rootCannotReach reports whether err says that root cannot reach the running service through its socket. The
// steampipe user can still reach it over TCP, to count its clients.
func rootCannotReach(err error) bool {
	return errors.Is(err, errStartedByOlderVersion) || errors.Is(err, errRootSocketGone)
}

var errSocketPathTooLong = errors.New("the database socket path is too long")

// socketDirFor is the directory where a postgres that Steampipe starts on dataDir makes its unix socket: the
// data directory, unless STEAMPIPE_DATABASE_SOCKET_DIR names another one. A deep install directory makes the
// socket path in the data directory longer than the OS allows, and the variable moves the socket out of it
// without moving the data. A relative directory is taken from the working directory, as the install directory is.
func socketDirFor(dataDir string) string {
	dir := os.Getenv(constants.EnvDatabaseSocketDir)
	if dir == "" {
		return dataDir
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// postgresSocketArgs are the settings that every postgres Steampipe starts on dataDir gets: the socket goes in
// socketDirFor(dataDir), and only the OS user who runs postgres can open it. Postgres does not start unless the
// data directory belongs to that user and no other user can write to it, so no other user can make a file in the
// socket's place there. A directory from STEAMPIPE_DATABASE_SOCKET_DIR gets the same guarantee from
// prepareSocketDir.
func postgresSocketArgs(dataDir string, port int) ([]string, error) {
	socketDir := socketDirFor(dataDir)
	if err := socketPathLengthError(socketDir, port); err != nil {
		return nil, err
	}
	if socketDir != dataDir {
		if err := prepareSocketDir(socketDir); err != nil {
			return nil, err
		}
	}
	return []string{
		// postgres splits this setting on commas unless an element is double-quoted,
		// and a double quote inside a quoted element is doubled
		"-c", fmt.Sprintf(`unix_socket_directories="%s"`, strings.ReplaceAll(socketDir, `"`, `""`)),
		"-c", "unix_socket_permissions=0700",
	}, nil
}

// prepareSocketDir makes the directory that STEAMPIPE_DATABASE_SOCKET_DIR names, private to the user, when it is
// missing. It refuses a directory that another user could make a file in, as that user could then put their own
// socket in the place of the one root connects to: a link, a directory owned by another user, or a directory that
// its group or others can write to.
func prepareSocketDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("could not make the database socket directory %s, set by %s: %w", dir, constants.EnvDatabaseSocketDir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("the database socket directory %s, set by %s, is a link: set %s to the directory it points to", dir, constants.EnvDatabaseSocketDir, constants.EnvDatabaseSocketDir)
	case !info.IsDir():
		return fmt.Errorf("the database socket directory %s, set by %s, is not a directory", dir, constants.EnvDatabaseSocketDir)
	case info.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("other users can write to the database socket directory %s, set by %s: run `chmod go-w %s`, or set %s to a directory that only you can write to", dir, constants.EnvDatabaseSocketDir, dir, constants.EnvDatabaseSocketDir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("the database socket directory %s, set by %s, is owned by another user (uid %d), not by the user who runs Steampipe (uid %d)", dir, constants.EnvDatabaseSocketDir, stat.Uid, os.Getuid())
	}
	return nil
}

// libpqSocketDir is the directory to give pg_dump and pg_restore for the socket in socketDir. libpq
// splits a host on commas with no way to quote one, so a directory with a comma is reached through
// a private temporary directory that holds a link to the socket. cleanup removes it.
func libpqSocketDir(socketDir string, port int) (dir string, cleanup func(), err error) {
	if !strings.Contains(socketDir, ",") {
		return socketDir, func() {}, nil
	}
	tmp := os.TempDir()
	if strings.Contains(tmp, ",") {
		tmp = "/tmp"
	}
	dir, err = os.MkdirTemp(tmp, "steampipe-socket-")
	if err != nil {
		return "", nil, err
	}
	// the link is a socket path too, so it has the same limit
	if socketPathLengthError(dir, port) != nil && tmp != "/tmp" {
		_ = os.RemoveAll(dir)
		if dir, err = os.MkdirTemp("/tmp", "steampipe-socket-"); err != nil {
			return "", nil, err
		}
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	if err := os.Symlink(rootSocketPath(socketDir, port), rootSocketPath(dir, port)); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func rootSocketPath(socketDir string, port int) string {
	return filepath.Join(socketDir, fmt.Sprintf(".s.PGSQL.%d", port))
}

// maxSocketPathLength is the longest unix socket path the OS accepts: the size of sun_path, less
// its closing NUL.
func maxSocketPathLength() int {
	if runtime.GOOS == "linux" {
		return 107
	}
	return 103
}

// checkSocketPathLength refuses the socket path of a postgres that Steampipe starts on dataDir when it
// is too long for the OS. Postgres would fail to start with "could not create any Unix-domain sockets",
// which does not say what to do.
func checkSocketPathLength(dataDir string, port int) error {
	return socketPathLengthError(socketDirFor(dataDir), port)
}

// socketPathLengthError refuses a socket path in socketDir that is too long for the OS.
func socketPathLengthError(socketDir string, port int) error {
	path := rootSocketPath(socketDir, port)
	if limit := maxSocketPathLength(); len(path) > limit {
		return fmt.Errorf("%w: %s is %d bytes, and %s allows at most %d. %s", errSocketPathTooLong, path, len(path), runtime.GOOS, limit, socketPathAdvice())
	}
	return nil
}

// socketPathAdvice says how to make a socket path that is too long shorter. Without
// STEAMPIPE_DATABASE_SOCKET_DIR, it is to move the install directory, which keeps the database: a new,
// empty one would leave it behind. Or to set the variable, which leaves the database where it is.
func socketPathAdvice() string {
	if os.Getenv(constants.EnvDatabaseSocketDir) != "" {
		return fmt.Sprintf("Set %s to a shorter directory that only you can write to", constants.EnvDatabaseSocketDir)
	}
	return fmt.Sprintf("Move %s to a shorter path and set %s to it, or set %s to a short directory that only you can write to", app_specific.InstallDir, constants.EnvInstallDir, constants.EnvDatabaseSocketDir)
}

// socketPathFixed completes the sentence "Once ..." that says what makes a socket path that is too long
// short enough.
func socketPathFixed() string {
	if os.Getenv(constants.EnvDatabaseSocketDir) != "" {
		return fmt.Sprintf("%s names a shorter directory", constants.EnvDatabaseSocketDir)
	}
	return fmt.Sprintf("the install directory is moved, or %s is set", constants.EnvDatabaseSocketDir)
}

// rootConnectionParams are the connection parameters for every connection that Steampipe makes as
// root: the unix socket, which does not use SSL. The database is up to the
// caller. The host is left out because pgx splits it on commas: the caller sets it with
// setRootSocketHost after parsing.
func rootConnectionParams(port int) map[string]string {
	return map[string]string{
		"port":    fmt.Sprint(port),
		"user":    constants.DatabaseSuperUser,
		"sslmode": "disable",
	}
}

// setRootSocketHost points a parsed connection at the socket in socketDir.
func setRootSocketHost(config *pgx.ConnConfig, socketDir string) {
	config.Host = socketDir
	config.Fallbacks = nil
}

// checkRootSocket is for a root connection to a service that is already running, with its socket in
// socketDir. A missing socket means that an older Steampipe started the service.
func checkRootSocket(socketDir string, port int) error {
	_, err := os.Stat(rootSocketPath(socketDir, port))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w. Run `steampipe service stop`, then try again", errStartedByOlderVersion)
	}
	return err
}

// waitForRootSocket waits for the socket in socketDir of a postgres that is starting.
func waitForRootSocket(ctx context.Context, socketDir string, port int) error {
	path := rootSocketPath(socketDir, port)
	timeout := time.Duration(viper.GetInt(pconstants.ArgDatabaseStartTimeout)) * time.Second
	deadline := time.Now().Add(timeout)
	for {
		_, err := os.Stat(path)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s", path)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(constants.DBConnectionRetryBackoff):
		}
	}
}
