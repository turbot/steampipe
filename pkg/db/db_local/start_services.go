package db_local

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	psutils "github.com/shirou/gopsutil/process"
	"github.com/spf13/viper"
	"github.com/turbot/go-kit/helpers"
	"github.com/turbot/pipe-fittings/v2/app_specific"
	pconstants "github.com/turbot/pipe-fittings/v2/constants"
	perror_helpers "github.com/turbot/pipe-fittings/v2/error_helpers"
	putils "github.com/turbot/pipe-fittings/v2/utils"
	"github.com/turbot/steampipe-plugin-sdk/v6/sperr"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/db/db_common"
	"github.com/turbot/steampipe/v2/pkg/error_helpers"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
	"github.com/turbot/steampipe/v2/pkg/pluginmanager"
	"github.com/turbot/steampipe/v2/pkg/statushooks"
	"github.com/turbot/steampipe/v2/pkg/utils"
)

// StartResult is a pseudoEnum for outcomes of StartNewInstance
type StartResult struct {
	perror_helpers.ErrorAndWarnings
	Status             StartDbStatus
	DbState            *RunningDBInstanceInfo
	PluginManagerState *pluginmanager.State
	PluginManager      *pluginmanager.PluginManagerClient
}

func (r *StartResult) SetError(err error) *StartResult {
	r.Error = err
	r.Status = ServiceFailedToStart
	return r
}

// StartDbStatus is a pseudoEnum for outcomes of starting the db
type StartDbStatus int

const (
	// start from 1 to prevent confusion with int zero-value
	ServiceStarted StartDbStatus = iota + 1
	ServiceAlreadyRunning
	ServiceFailedToStart
)

// StartListenType is a pseudoEnum of network binding for postgres
type StartListenType string

const (
	// ListenTypeNetwork - bind to all known interfaces
	ListenTypeNetwork StartListenType = "network"
	// ListenTypeLocal - bind to localhost only
	ListenTypeLocal = "local"
)

// ToListenAddresses is transforms StartListenType known aliases into their actual value
func (slt StartListenType) ToListenAddresses() []string {
	switch slt {
	case ListenTypeNetwork:
		return []string{"*"}
	case ListenTypeLocal:
		return []string{"localhost"}
	}
	return strings.Split(string(slt), ",")
}

func StartServices(ctx context.Context, listenAddresses []string, port int, invoker constants.Invoker) *StartResult {
	putils.LogTime("db_local.StartServices start")
	defer putils.LogTime("db_local.StartServices end")

	// we want the service to always listen on IPv4 loopback
	if !putils.ListenAddressesContainsOneOfAddresses(listenAddresses, []string{"127.0.0.1", "*", "localhost"}) {
		log.Println("[TRACE] StartServices - prepending 127.0.0.1 to listenAddresses")
		listenAddresses = append([]string{"127.0.0.1"}, listenAddresses...)
	}

	res := &StartResult{}

	// if we were not successful, stop services again
	defer func() {
		if res.Status == ServiceStarted && res.Error != nil {
			_, _ = StopServices(ctx, false, invoker)
			res.Status = ServiceFailedToStart
		}
	}()

	res.DbState, res.Error = GetState()
	if res.Error != nil {
		return res
	}

	if res.DbState == nil {
		res = startDB(ctx, listenAddresses, port, invoker)
		if res.Error != nil {
			return res
		}
	} else {
		res.Status = ServiceAlreadyRunning
		res.Warnings = append(res.Warnings, fmt.Sprintf("Connected to existing Steampipe service running on port %d", res.DbState.Port))
		// if the service is already running, also load the state of the plugin manager
		pluginManagerState, err := pluginmanager.LoadState()
		if err != nil {
			res.Error = err
			return res
		}
		res.PluginManagerState = pluginManagerState
	}

	if res.Status == ServiceStarted {
		// execute post startup setup
		if err := postServiceStart(ctx, res); err != nil {
			// NOTE do not update res.Status - this will be done by defer block
			res.Error = err
			return res
		}

		// start plugin manager if needed
		pluginManager, pluginManagerState, err := ensurePluginManager(ctx)
		res.PluginManagerState = pluginManagerState
		res.PluginManager = pluginManager
		if err != nil {
			res.Error = err
			return res
		}

		statushooks.SetStatus(ctx, "Service startup complete")

	}
	return res
}

func ensurePluginManager(ctx context.Context) (*pluginmanager.PluginManagerClient, *pluginmanager.State, error) {
	// start the plugin manager if needed
	state, err := pluginmanager.LoadState()
	if err != nil {
		return nil, nil, err
	}

	if !state.Running {
		// get the location of the currently running steampipe process
		executable, err := os.Executable()
		if err != nil {
			log.Printf("[WARN] plugin manager start() - failed to get steampipe executable path: %s", err)
			return nil, nil, err
		}
		if state, err = pluginmanager.StartNewInstance(executable); err != nil {
			log.Printf("[WARN] StartServices plugin manager failed to start: %s", err)
			return nil, nil, err
		}
	}
	client, err := pluginmanager.NewPluginManagerClient(state)
	if err != nil {
		return nil, state, err
	}
	return client, state, nil
}

func postServiceStart(ctx context.Context, res *StartResult) error {
	conn, err := CreateLocalDbConnection(ctx, &CreateDbOptions{DatabaseName: res.DbState.Database, Username: constants.DatabaseSuperUser})
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	// setup internal schema
	if err := setupInternal(ctx, conn); err != nil {
		return err
	}

	statushooks.SetStatus(ctx, "Initialize steampipe_connection table")

	// ensure connection state table contains entries for all connections in connection config
	// (this is to allow for the race condition between polling connection state and calling refresh connections,
	// which does not update the connection_state with added connections until it has built the ConnectionUpdates
	if err := initializeConnectionStateTable(ctx, conn); err != nil {
		return err
	}
	if err := PopulatePluginTable(ctx, conn); err != nil {
		return err
	}

	statushooks.SetStatus(ctx, "Create steampipe_server_settings table")
	// create the server settings table
	// this table contains configuration that this instance of the service
	// is booting with
	if err := setupServerSettingsTable(ctx, conn); err != nil {
		return err
	}

	// if there is an unprocessed db backup file, restore it now
	if err := restoreDBBackup(ctx); err != nil {
		return sperr.WrapWithMessage(err, "failed to migrate db public schema")
	}

	// create the clone_foreign_schema function
	if _, err := executeSqlAsRoot(ctx, cloneForeignSchemaSQL); err != nil {
		return sperr.WrapWithMessage(err, "failed to create clone_foreign_schema function")
	}
	// create the clone_comments function
	if _, err := executeSqlAsRoot(ctx, cloneCommentsSQL); err != nil {
		return sperr.WrapWithMessage(err, "failed to create clone_comments function")
	}

	return nil
}

// StartDB starts the database if not already running
func startDB(ctx context.Context, listenAddresses []string, port int, invoker constants.Invoker) (res *StartResult) {
	log.Printf("[TRACE] StartDB invoker %s (listenAddresses=%s, port=%d)", invoker, listenAddresses, port)
	putils.LogTime("db.StartDB start")
	defer putils.LogTime("db.StartDB end")
	var postgresCmd *exec.Cmd

	res = &StartResult{}
	defer func() {
		if r := recover(); r != nil {
			res.Error = helpers.ToError(r)
		}
		// if there was an error and we started the service, stop it again
		if res.Error != nil {
			if res.Status == ServiceStarted {
				_, _ = StopServices(ctx, false, invoker)
			}
			// remove the state file if we are going back with an error
			_ = removeRunningInstanceInfo()
			// we are going back with an error
			// if the process was started, stop it (so that it removes its socket and lock file)
			stopPostgresAfterFailedStart(ctx, postgresCmd)
		}
	}()

	// remove the stale info file, ignoring errors - will overwrite anyway
	_ = removeRunningInstanceInfo()

	if err := putils.EnsureDirectoryPermission(filepaths.GetDataLocation()); err != nil {
		return res.SetError(fmt.Errorf("%s does not have the necessary permissions to start the service", filepaths.GetDataLocation()))
	}

	// Remove any old and expiring certificates
	if err := removeExpiringSelfIssuedCertificates(); err != nil {
		error_helpers.ShowWarning("failed to remove expired certificates")
		log.Println("[TRACE] failed to remove expired certificates", err)
	}

	// Generate the certificate if it fails then set the ssl to off
	if err := ensureCertificates(); err != nil {
		error_helpers.ShowWarning("self signed certificate creation failed, connecting to the database without SSL")
	}

	if err := putils.IsPortBindable(putils.GetFirstListenAddress(listenAddresses), port); err != nil {
		return res.SetError(fmt.Errorf("cannot listen on port %d and %s %s. To check if there's any other steampipe services running, use %s", pconstants.Bold(port), putils.Pluralize("address", len(listenAddresses)), pconstants.Bold(strings.Join(listenAddresses, ",")), pconstants.Bold("steampipe service status --all")))
	}

	if err := migrateLegacyPasswordFile(); err != nil {
		return res.SetError(err)
	}

	password, err := resolvePassword()
	if err != nil {
		return res.SetError(err)
	}

	postgresCmd, err = startPostgresProcess(ctx, listenAddresses, port, invoker)
	if err != nil {
		return res.SetError(err)
	}

	// create a RunningInfo with empty database name
	// we need this to connect to the service using 'root', required retrieve the name of the installed database
	res.DbState = newRunningDBInstanceInfo(postgresCmd, listenAddresses, port, "", password, invoker)
	err = res.DbState.Save()
	if err != nil {
		return res.SetError(err)
	}

	databaseName, err := getDatabaseName(ctx, filepaths.GetDataLocation(), port)
	if err != nil {
		return res.SetError(err)
	}

	res.DbState, err = updateDatabaseNameInRunningInfo(ctx, databaseName)
	if err != nil {
		return res.SetError(err)
	}

	err = setServicePassword(ctx, password)
	if err != nil {
		return res.SetError(err)
	}

	err = ensureService(ctx, databaseName)
	if err != nil {
		return res.SetError(err)
	}

	// release the process - let the OS adopt it, so that we can exit
	err = postgresCmd.Process.Release()
	if err != nil {
		return res.SetError(err)
	}

	putils.LogTime("postgresCmd end")
	res.Status = ServiceStarted
	return res
}

// stopPostgresAfterFailedStart stops the postgres that a start that then failed had started. Postgres is
// stopped with the usual shutdown steps, so that it removes its own socket and lock file: a postgres that
// is killed cannot, and its stale files stay in the socket directory (with STEAMPIPE_DATABASE_SOCKET_DIR
// nothing ever starts in that directory again to replace them). Only a postgres that does not stop that
// way is killed, so that a failed start never leaves a postgres process behind.
func stopPostgresAfterFailedStart(ctx context.Context, postgresCmd *exec.Cmd) {
	if postgresCmd == nil || postgresCmd.Process == nil {
		return
	}
	process, err := psutils.NewProcess(int32(postgresCmd.Process.Pid)) //nolint:gosec // G115: an OS process ID, which never exceeds int32 range on any supported platform
	if err == nil {
		err = doThreeStepPostgresExit(ctx, process)
	}
	if err != nil {
		log.Printf("[WARN] could not stop postgres after a failed start, killing it: %s", err)
		_ = postgresCmd.Process.Kill()
	}
}

func ensureService(ctx context.Context, databaseName string) error {
	connection, err := CreateLocalDbConnection(ctx, &CreateDbOptions{DatabaseName: databaseName, Username: constants.DatabaseSuperUser})
	if err != nil {
		return err
	}
	defer connection.Close(ctx)

	// ensure the foreign server exists in the database
	err = ensureSteampipeServer(ctx, connection)
	if err != nil {
		return err
	}

	// ensure that the necessary extensions are installed in the database
	err = ensurePgExtensions(ctx, connection)
	if err != nil {
		// there was a problem with the installation
		return err
	}

	// ensure permissions for writing to temp tables
	err = ensureTempTablePermissions(ctx, databaseName, connection)
	if err != nil {
		return err
	}

	return nil
}

var errNoSteampipeDatabase = errors.New("the server holds no Steampipe database to connect to")

// getDatabaseName connects to the service and retrieves the database name
func getDatabaseName(ctx context.Context, dataDir string, port int) (string, error) {
	databaseName, err := retrieveDatabaseNameFromService(ctx, dataDir, port)
	if err != nil {
		return "", err
	}
	if len(databaseName) == 0 {
		return "", errNoSteampipeDatabase
	}
	return databaseName, nil
}

func resolvePassword() (string, error) {
	// get the password from the password file
	password, err := readPasswordFile()
	if err != nil {
		return "", err
	}

	// if a password was set through the `STEAMPIPE_DATABASE_PASSWORD` environment variable
	// or through the `--database-password` cmdline flag, then use that for this session
	// instead of the default one
	if viper.IsSet(pconstants.ArgServicePassword) {
		password = viper.GetString(pconstants.ArgServicePassword)
	}
	return password, nil
}

func startPostgresProcess(ctx context.Context, listenAddresses []string, port int, invoker constants.Invoker) (*exec.Cmd, error) {
	if error_helpers.IsContextCanceled(ctx) {
		return nil, ctx.Err()
	}

	if err := writePGConf(ctx); err != nil {
		return nil, err
	}
	if err := preparePgHbaConf(filepaths.GetDataLocation()); err != nil {
		return nil, err
	}

	postgresCmd, err := createCmd(ctx, port, listenAddresses)
	if err != nil {
		return nil, err
	}
	log.Printf("[TRACE] startPostgresProcess - postgres command: %s", postgresCmd)

	setupLogCollection(postgresCmd)
	err = postgresCmd.Start()
	if err != nil {
		return nil, err
	}

	return postgresCmd, nil
}

func retrieveDatabaseNameFromService(ctx context.Context, dataDir string, port int) (string, error) {
	connection, err := createMaintenanceClient(ctx, dataDir, port)
	if err != nil {
		// its message says what to do
		var stop *pgHbaStopError
		if errors.As(err, &stop) {
			return "", err
		}
		return "", fmt.Errorf("failed to connect to the database: %v", err)
	}
	defer connection.Close(ctx)

	out := connection.QueryRow(ctx, "select datname from pg_database where datistemplate=false AND datname <> 'postgres';")

	var databaseName string
	err = out.Scan(&databaseName)
	if err != nil {
		// no row means the server holds no Steampipe database: getDatabaseName reports that
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}

	return databaseName, nil
}

func writePGConf(ctx context.Context) error {
	// Apply default settings in conf files
	err := os.WriteFile(filepaths.GetPostgresqlConfLocation(), []byte(constants.PostgresqlConfContent), 0600)
	if err != nil {
		return err
	}
	err = os.WriteFile(filepaths.GetSteampipeConfLocation(), []byte(constants.SteampipeConfContent), 0600)
	if err != nil {
		return err
	}

	// create the postgresql.conf.d location, don't fail if it errors
	err = os.MkdirAll(filepaths.GetPostgresqlConfDLocation(), 0700)
	if err != nil {
		return err
	}
	return nil
}

func updateDatabaseNameInRunningInfo(ctx context.Context, databaseName string) (*RunningDBInstanceInfo, error) {
	runningInfo, err := loadRunningInstanceInfo()
	if err != nil {
		return runningInfo, err
	}
	runningInfo.Database = databaseName
	return runningInfo, runningInfo.Save()
}

func createCmd(ctx context.Context, port int, listenAddresses []string) (*exec.Cmd, error) {
	socketArgs, err := postgresSocketArgs(filepaths.GetDataLocation(), port)
	if err != nil {
		return nil, err
	}

	postgresCmd := exec.Command( //nolint:gosec // G204: filepaths.GetPostgresBinaryExecutablePath() is steampipe's own installed postgres binary path, not user input
		filepaths.GetPostgresBinaryExecutablePath(),
		// by this time, we are sure that the port is free to listen to
		"-p", fmt.Sprint(port),
		"-c", fmt.Sprintf("listen_addresses=%s", strings.Join(listenAddresses, ",")),
		"-c", fmt.Sprintf("application_name=%s", app_specific.AppName),
		"-c", fmt.Sprintf("cluster_name=%s", app_specific.AppName),

		// log directory
		"-c", fmt.Sprintf("log_directory=%s", filepaths.EnsureLogDir()),

		// If ssl is off  it doesnot matter what we pass in the ssl_cert_file and ssl_key_file
		// SSL will only get validated if ssl is on
		"-c", fmt.Sprintf("ssl=%s", sslStatus()),
		"-c", fmt.Sprintf("ssl_cert_file=%s", filepaths.GetServerCertLocation()),
		"-c", fmt.Sprintf("ssl_key_file=%s", filepaths.GetServerCertKeyLocation()),

		// Data Directory
		"-D", filepaths.GetDataLocation())

	postgresCmd.Args = append(postgresCmd.Args, socketArgs...)
	postgresCmd.Env = append(os.Environ(), fmt.Sprintf("STEAMPIPE_INSTALL_DIR=%s", app_specific.InstallDir))

	if sslpassword := viper.GetString(pconstants.ArgDatabaseSSLPassword); sslpassword != "" {
		// postgres runs ssl_passphrase_command with /bin/sh, and every local user can read
		// the postgres command line - so give postgres the passphrase in its environment,
		// and use a fixed command that prints it (postgres replaces %% with %)
		postgresCmd.Args = append(
			postgresCmd.Args,
			"-c", "ssl_passphrase_command_supports_reload=true",
			"-c", fmt.Sprintf(`ssl_passphrase_command=printf '%%%%s' "$%s"`, constants.EnvDatabaseSSLPassword),
		)
		postgresCmd.Env = append(postgresCmd.Env, fmt.Sprintf("%s=%s", constants.EnvDatabaseSSLPassword, sslpassword))
	}

	//  Check if the /etc/ssl directory exist in os
	dirExist, _ := os.Stat(constants.SslConfDir)
	_, envVariableExist := os.LookupEnv("OPENSSL_CONF")

	// This is particularly required for debian:buster
	// https://github.com/kelaberetiv/TagUI/issues/787
	// For other os the env variable OPENSSL_CONF
	// does not matter so its safe to put
	// this in env variable
	// Tested in amazonlinux, debian:buster, ubuntu, mac
	if dirExist != nil && !envVariableExist {
		postgresCmd.Env = append(postgresCmd.Env, fmt.Sprintf("OPENSSL_CONF=%s", constants.SslConfDir))
	}

	// set group pgid attributes on the command to ensure the process is not shutdown when its parent terminates
	postgresCmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:    true,
		Foreground: false,
	}

	return postgresCmd, nil
}

func setupLogCollection(cmd *exec.Cmd) {
	logChannel, stopListenFn, err := setupLogCollector(cmd)
	if err == nil {
		go traceoutServiceLogs(logChannel, stopListenFn)
	} else {
		// this is a convenience and therefore, we shouldn't error out if we
		// are not able to capture the logs.
		// instead, log to TRACE that we couldn't and continue
		log.Println("[TRACE] Warning: Could not attach to service logs")
	}
}

func traceoutServiceLogs(logChannel chan string, stopLogStreamFn func()) {
	for logLine := range logChannel {
		log.Printf("[TRACE] SERVICE: %s\n", logLine)
		if strings.Contains(logLine, "Future log output will appear in") {
			stopLogStreamFn()
			break
		}
	}
}

func setServicePassword(ctx context.Context, password string) error {
	connection, err := CreateLocalDbConnection(ctx, &CreateDbOptions{DatabaseName: "postgres", Username: constants.DatabaseSuperUser})
	if err != nil {
		return err
	}
	defer connection.Close(ctx)
	statements := []string{
		"LOCK TABLE pg_user IN SHARE ROW EXCLUSIVE MODE;",
		// ALTER USER cannot take a bind parameter, so the password is quoted as a literal
		fmt.Sprintf(`ALTER USER steampipe WITH PASSWORD %s;`, quoteLiteral(password)),
	}
	_, err = ExecuteSqlInTransaction(ctx, connection, statements...)
	return err
}

// quoteLiteral quotes s as a SQL string literal. It is correct whether or not
// standard_conforming_strings is on.
func quoteLiteral(s string) string {
	s = strings.ReplaceAll(s, `'`, `''`)
	if strings.Contains(s, `\`) {
		return `E'` + strings.ReplaceAll(s, `\`, `\\`) + `'`
	}
	return `'` + s + `'`
}

func setupLogCollector(postgresCmd *exec.Cmd) (chan string, func(), error) {
	var publishChannel chan string

	stdoutPipe, err := postgresCmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	stderrPipe, err := postgresCmd.StderrPipe()
	if err != nil {
		return nil, nil, err
	}
	closeFunction := func() {
		// close the sources to make sure they don't send anymore data
		stdoutPipe.Close()
		stderrPipe.Close()

		// always close from the sender
		close(publishChannel)
	}
	stdoutScanner := bufio.NewScanner(stdoutPipe)
	stderrScanner := bufio.NewScanner(stderrPipe)

	stdoutScanner.Split(bufio.ScanLines)
	stderrScanner.Split(bufio.ScanLines)

	// create a channel with a big buffer, so that it doesn't choke
	publishChannel = make(chan string, 1000)

	go func() {
		for stdoutScanner.Scan() {
			line := stdoutScanner.Text()
			if len(line) > 0 {
				publishChannel <- line
			}
		}
	}()

	go func() {
		for stderrScanner.Scan() {
			line := stderrScanner.Text()
			if len(line) > 0 {
				publishChannel <- line
			}
		}
	}()

	return publishChannel, closeFunction, nil
}

// ensures that the necessary extensions are installed on the database
func ensurePgExtensions(ctx context.Context, rootClient *pgx.Conn) error {
	extensions := []string{
		"tablefunc",
		"ltree",
	}

	var errors []error
	for _, extn := range extensions {
		_, err := rootClient.Exec(ctx, fmt.Sprintf("create extension if not exists %s", db_common.PgEscapeName(extn)))
		if err != nil {
			errors = append(errors, err)
		}
	}
	return error_helpers.CombineErrors(errors...)
}

// ensures that the 'steampipe' foreign server exists
//
//	(re)install FDW and creates server if it doesn't
func ensureSteampipeServer(ctx context.Context, rootClient *pgx.Conn) error {
	res := rootClient.QueryRow(ctx, "select srvname from pg_catalog.pg_foreign_server where srvname='steampipe'")

	var serverName string
	err := res.Scan(&serverName)
	// if there is an error, we need to reinstall the foreign server
	if err != nil {
		return installForeignServer(ctx, rootClient)
	}
	return nil
}

// ensures that the 'steampipe_users' role has permissions to work with temporary tables
// this is done during database installation, but we need to migrate current installations
func ensureTempTablePermissions(ctx context.Context, databaseName string, rootClient *pgx.Conn) error {
	statements := []string{
		"lock table pg_namespace;",
		fmt.Sprintf("grant temporary on database %s to %s", databaseName, constants.DatabaseUser),
	}
	if _, err := ExecuteSqlInTransaction(ctx, rootClient, statements...); err != nil {
		return err
	}
	return nil
}

// kill all postgres processes that were started as part of steampipe (if any), whichever install directory
// they belong to. Only `service stop --force` wants this: it stops every Steampipe service on the machine.
func killInstanceIfAny(ctx context.Context) (bool, error) {
	processes, err := FindAllSteampipePostgresInstances(ctx)
	if err != nil {
		return false, err
	}
	return stopPostgresProcesses(ctx, processes)
}

// killInstanceInDataDirIfAny stops the steampipe postgres processes that run on the given data directory, and
// no others: a service from another install directory is left alone. It reports whether it stopped any.
func killInstanceInDataDirIfAny(ctx context.Context, dataDir string) bool {
	processes, err := FindAllSteampipePostgresInstances(ctx)
	if err != nil {
		return false
	}
	var own []*psutils.Process
	for _, p := range processes {
		cmdLine, err := readProcessCmdline(ctx, p)
		if err != nil {
			continue
		}
		if processUsesDataDir(ctx, p, cmdLine, dataDir) {
			own = append(own, p)
		}
	}
	stopped, _ := stopPostgresProcesses(ctx, own)
	return stopped
}

// stopPostgresProcesses stops each process, and reports whether there were any. The error names each process that
// did not stop. A postgres main process is never sent SIGKILL (doThreeStepPostgresExit).
func stopPostgresProcesses(ctx context.Context, processes []*psutils.Process) (bool, error) {
	wg := sync.WaitGroup{}
	errs := make([]error, len(processes))
	for i, process := range processes {
		wg.Add(1)
		go func(i int, p *psutils.Process) {
			defer wg.Done()
			if err := doThreeStepPostgresExit(ctx, p); err != nil {
				// a process that exited by itself since it was listed is stopped
				if exists, _ := utils.PidExists(int(p.Pid)); exists {
					errs[i] = err
				}
			}
		}(i, process)
	}
	wg.Wait()
	return len(processes) > 0, errors.Join(errs...)
}

// postgresDataDirArg returns the data directory a postgres command line was given: `-D dir`, `-Ddir`,
// `--pgdata dir` or `--pgdata=dir`.
func postgresDataDirArg(cmdline []string) (string, bool) {
	for i, arg := range cmdline {
		switch {
		case arg == "-D" || arg == "--pgdata":
			if i+1 < len(cmdline) {
				return cmdline[i+1], true
			}
		case strings.HasPrefix(arg, "--pgdata="):
			return strings.TrimPrefix(arg, "--pgdata="), true
		case strings.HasPrefix(arg, "-D") && len(arg) > 2:
			return strings.TrimPrefix(arg, "-D"), true
		}
	}
	return "", false
}

// processUsesDataDir reports whether a postgres process runs on dataDir. An absolute data directory on its command
// line is compared as it is. A relative one means nothing without the directory it was started from, but postgres
// changes into its data directory when it starts, so the process's working directory is its data directory. A process
// that cannot be placed never matches, so it is left running.
func processUsesDataDir(ctx context.Context, p *psutils.Process, cmdline []string, dataDir string) bool {
	arg, ok := postgresDataDirArg(cmdline)
	if !ok || arg == "" || dataDir == "" {
		return false
	}
	// the install directory may itself be relative (STEAMPIPE_INSTALL_DIR=sp), to this process's working directory
	absDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return false
	}
	if filepath.IsAbs(arg) {
		return samePath(arg, absDataDir)
	}
	cwd, err := readProcessCwd(ctx, p)
	if err != nil || cwd == "" {
		return false
	}
	return samePath(cwd, absDataDir)
}

// samePath compares two paths after cleaning them, and after resolving links if both resolve (macOS /tmp is a link).
func samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	resolvedA, errA := filepath.EvalSymlinks(a)
	resolvedB, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && resolvedA == resolvedB
}

func FindAllSteampipePostgresInstances(ctx context.Context) ([]*psutils.Process, error) {
	return findSteampipePostgresInstances(ctx, listAllProcesses)
}

// listAllProcesses is a variable so tests can skip reading every process on the machine, which takes seconds on macOS
var listAllProcesses = psutils.ProcessesWithContext

// readProcessCmdline is a variable so tests can simulate a process whose
// command line is still empty when first read.
var readProcessCmdline = func(ctx context.Context, p *psutils.Process) ([]string, error) {
	return p.CmdlineSliceWithContext(ctx)
}

// readProcessCwd is a variable so tests can give a process the working directory real postgres would have. Where the
// platform cannot report it (gopsutil does not on macOS) it returns an error, and the process cannot be placed.
var readProcessCwd = func(ctx context.Context, p *psutils.Process) (string, error) {
	return p.CwdWithContext(ctx)
}

const (
	emptyCmdlineRetries    = 5
	emptyCmdlineRetryDelay = 20 * time.Millisecond
	recentlyStartedWindow  = 10 * time.Second
)

// findSteampipePostgresInstances returns the running steampipe postgres
// processes. A process that cannot be read is treated as not being one. So is
// one with an empty command line, except that if it started in the last 10
// seconds it is read again for up to about 100ms first. If ctx is cancelled
// during that wait, it returns the matches found so far together with ctx.Err().
func findSteampipePostgresInstances(ctx context.Context, listProcesses func(context.Context) ([]*psutils.Process, error)) ([]*psutils.Process, error) {
	var instances []*psutils.Process
	allProcesses, err := listProcesses(ctx)
	if err != nil {
		log.Println("[TRACE] FindAllSteampipePostgresInstances - error retrieving process list: ", err.Error())
		return nil, err
	}
	// a process that has only just started can report an empty command line on
	// Linux, so those are read again below
	var emptyCmdline []*psutils.Process
	scan := func(processes []*psutils.Process) {
		emptyCmdline = nil
		for _, p := range processes {
			cmdLine, err := readProcessCmdline(ctx, p)
			if err != nil {
				// the process may have exited since the list was taken, or its
				// command line may not be readable by this user
				log.Printf("[TRACE] FindAllSteampipePostgresInstances - skipping pid %d, error retrieving cmdline: %s", p.Pid, err.Error())
				continue
			}
			if len(cmdLine) == 0 {
				// kernel threads and zombies always read empty, so only a
				// recently started process is worth reading again
				if createdMs, err := p.CreateTimeWithContext(ctx); err == nil &&
					time.Since(time.UnixMilli(createdMs)) < recentlyStartedWindow {
					emptyCmdline = append(emptyCmdline, p)
				}
				continue
			}
			if isSteampipePostgresProcess(ctx, cmdLine) {
				instances = append(instances, p)
			}
		}
	}
	scan(allProcesses)
	for attempt := 0; attempt < emptyCmdlineRetries && len(emptyCmdline) > 0; attempt++ {
		select {
		case <-ctx.Done():
			return instances, ctx.Err()
		case <-time.After(emptyCmdlineRetryDelay):
		}
		scan(emptyCmdline)
	}
	return instances, nil
}

func isSteampipePostgresProcess(ctx context.Context, cmdline []string) bool {
	if len(cmdline) < 1 {
		return false
	}
	// argv[0] is normally the postgres binary. gopsutil splits a command line
	// on spaces (macOS ps, and Windows), so a space in the install path leaves
	// that binary in a later argument: "/Users/me/My" then "Stuff/bin/postgres".
	// The binary name itself has no space. Another postgres without
	// application_name=<app> is not this service.
	if !cmdlineNamesPostgresBinary(cmdline) {
		return false
	}
	return slices.Contains(cmdline, fmt.Sprintf("application_name=%s", app_specific.AppName))
}

func cmdlineNamesPostgresBinary(cmdline []string) bool {
	if strings.Contains(cmdline[0], "postgres") {
		return true
	}
	for _, arg := range cmdline[1:] {
		base := arg
		if i := strings.LastIndexAny(arg, `/\`); i >= 0 {
			base = arg[i+1:]
		}
		if base == "postgres" || base == "postgres.exe" {
			return true
		}
	}
	return false
}

// pathIsUnder reports whether path is dir or inside it, by whole path elements: /a/sp-10 is not under /a/sp-1.
func pathIsUnder(path, dir string) bool {
	absPath, errPath := filepath.Abs(path)
	absDir, errDir := filepath.Abs(dir)
	if errPath != nil || errDir != nil {
		return false
	}
	under := func(p, d string) bool {
		rel, err := filepath.Rel(d, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if under(absPath, absDir) {
		return true
	}
	resolvedPath, errPath := filepath.EvalSymlinks(absPath)
	resolvedDir, errDir := filepath.EvalSymlinks(absDir)
	return errPath == nil && errDir == nil && under(resolvedPath, resolvedDir)
}

// processBelongsToInstall reports whether a postgres process runs from installDir: its binary is in it, or, when the
// binary was started by a relative path, its working directory is (postgres changes into its data directory, which is
// in the install directory too). A process that cannot be placed does not belong to it.
func processBelongsToInstall(ctx context.Context, p *psutils.Process, cmdline []string, installDir string) bool {
	if len(cmdline) == 0 || installDir == "" {
		return false
	}
	if filepath.IsAbs(cmdline[0]) {
		return pathIsUnder(cmdline[0], installDir)
	}
	cwd, err := readProcessCwd(ctx, p)
	if err != nil || cwd == "" {
		return false
	}
	return pathIsUnder(cwd, installDir)
}
