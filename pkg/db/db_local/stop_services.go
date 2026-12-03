package db_local

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	psutils "github.com/shirou/gopsutil/process"
	putils "github.com/turbot/pipe-fittings/v2/utils"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/constants/runtime"
	"github.com/turbot/steampipe/v2/pkg/db/db_common"
	"github.com/turbot/steampipe/v2/pkg/error_helpers"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
	"github.com/turbot/steampipe/v2/pkg/pluginmanager"
	"github.com/turbot/steampipe/v2/pkg/statushooks"
	"github.com/turbot/steampipe/v2/pkg/utils"
)

// StopStatus is a pseudoEnum for service stop result
type StopStatus int

const (
	// start from 1 to prevent confusion with int zero-value
	ServiceStopped StopStatus = iota + 1
	ServiceNotRunning
	ServiceStopFailed
	ServiceStopTimedOut
)

// ShutdownService stops a database service that was not started by `steampipe service`, unless other Steampipe
// clients are connected to it. If the clients cannot be counted, another session may be using the service, so it is
// left running and one warning says how to stop it.
func ShutdownService(ctx context.Context, invoker constants.Invoker) {
	putils.LogTime("db_local.ShutdownService start")
	defer putils.LogTime("db_local.ShutdownService end")

	if error_helpers.IsContextCanceled(ctx) {
		ctx = context.Background()
	}

	status, _ := GetState()

	// if the service is not running or it was invoked by 'steampipe service',
	// then we don't shut it down
	if status == nil || status.Invoker == constants.InvokerService {
		return
	}

	// how many clients are connected
	// under a fresh context
	clientCounts, err := GetClientCount(context.Background())
	if err != nil {
		// without a count we cannot tell that nobody else is using the service, and stopping it would end
		// another session's query. The next session to exit counts again, and `service stop --force` stops it
		log.Printf("[INFO] ShutdownService not closing database service - %s", err)
		error_helpers.ShowWarning(fmt.Sprintf("the Steampipe service was left running because the other Steampipe sessions could not be counted: %s\nThe next session to exit stops it, or run `steampipe service stop --force`", err))
		return
	}
	// if there are other clients connected
	if clientCounts.SteampipeClients > 0 {
		// there are other steampipe clients connected to the database
		// we don't need to stop the service
		// the last one to exit will shutdown the service
		log.Printf("[INFO] ShutdownService not closing database service - %d steampipe %s connected", clientCounts.SteampipeClients, putils.Pluralize("client", clientCounts.SteampipeClients))
		return
	}

	// we can shut down the database
	stopStatus, err := StopServices(ctx, false, invoker)
	if err != nil {
		error_helpers.ShowError(ctx, err)
	}
	if stopStatus == ServiceStopped {
		return
	}

	// shutdown failed - try to force stop
	_, err = StopServices(ctx, true, invoker)
	if err != nil {
		error_helpers.ShowError(ctx, err)
	}

}

type ClientCount struct {
	SteampipeClients     int
	PluginManagerClients int
	TotalClients         int
}

// GetClientCount returns the number of connections to the service from anyone other than
// _this_execution_ of steampipe
//
// We assume that any connections from this execution will eventually be closed
// - if there are any other external connections, we cannot shut down the database
//
// this is to handle cases where either a third party tool is connected to the database,
// or other Steampipe sessions are attached to an already running Steampipe service
// - we do not want the db service being closed underneath them
//
// note: we need the PgClientAppName check to handle the case where there may be one or more open DB connections
// from this instance at the time of shutdown - for example when a control run is cancelled
// If we do not exclude connections from this execution, the DB will not be shut down after a cancellation
//
// root cannot reach a service an older version started, or one whose socket was removed, so its clients are then
// counted as the steampipe user. If that count fails too, the error wraps errStartedByOlderVersion or
// errRootSocketGone, as the root connection's did.
func GetClientCount(ctx context.Context) (*ClientCount, error) {
	putils.LogTime("db_local.GetClientCount start")
	defer putils.LogTime("db_local.GetClientCount end")

	counts, err := countClients(ctx, &CreateDbOptions{Username: constants.DatabaseSuperUser})
	if !rootCannotReach(err) {
		return counts, err
	}
	// root cannot reach the service. The steampipe user can, with the service's password for a pg_hba.conf rule
	// that requires one.
	rootErr, advice := errStartedByOlderVersion, "Stop it with the version of Steampipe that started it, or disconnect its clients and run `steampipe service stop --force`, which stops every Steampipe service on this machine"
	if errors.Is(err, errRootSocketGone) {
		rootErr, advice = errRootSocketGone, "Disconnect its clients and run `steampipe service stop --force`, which stops every Steampipe service on this machine"
	}
	state, stateErr := GetState()
	if stateErr != nil || state == nil {
		// the service stopped since, or its state cannot be read
		return nil, err
	}
	counts, err = countClients(ctx, &CreateDbOptions{Username: constants.DatabaseUser, Password: state.Password})
	if err != nil {
		return nil, fmt.Errorf("%w, and its clients could not be counted as %s: %w. %s", rootErr, constants.DatabaseUser, err, advice)
	}
	return counts, nil
}

// countClients is GetClientCount, connected with opts. Root sees every session. Any other user sees only the
// database, user and application name of another role's sessions, so those are counted by their database and user.
func countClients(ctx context.Context, opts *CreateDbOptions) (*ClientCount, error) {
	client, err := CreateLocalDbConnection(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer client.Close(ctx)

	query := `
SELECT
  application_name,
  count(*)
FROM
  pg_stat_activity
WHERE
  (
	-- network client processes which are client backends
    (client_port IS NOT NULL AND backend_type=$1)
	OR
	-- another role's session in a database, seen by a user that is not root. Postgres's own processes have
	-- no database or no user
    (backend_type IS NULL AND datid IS NOT NULL AND usesysid IS NOT NULL)
  )
	AND
	-- which are not connections from this application
  application_name!=$2
GROUP BY application_name
`

	log.Println("[INFO] ClientConnectionAppName: ", runtime.ClientConnectionAppName)
	rows, err := client.Query(ctx, query, "client backend", runtime.ClientConnectionAppName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return countClientsFromRows(rows)
}

// countClientsFromRows adds up the (application_name, count) rows of countClients's query
func countClientsFromRows(rows pgx.Rows) (*ClientCount, error) {
	counts := &ClientCount{}
	for rows.Next() {
		var appName string
		var count int

		if err := rows.Scan(&appName, &count); err != nil {
			return nil, err
		}
		log.Printf("[INFO] appName: %s, count: %d", appName, count)

		counts.TotalClients += count

		if db_common.IsClientAppName(appName) {
			counts.SteampipeClients += count
		}

		// plugin manager uses the service prefix
		if db_common.IsServiceAppName(appName) {
			counts.PluginManagerClients += count
		}
	}
	// a query that fails partway stops Next, and leaves its error here
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return counts, nil
}

// StopServices searches for and stops the running instance. Does nothing if an instance was not found
func StopServices(ctx context.Context, force bool, invoker constants.Invoker) (status StopStatus, e error) {
	log.Printf("[TRACE] StopDB invoker %s, force %v", invoker, force)
	putils.LogTime("db_local.StopDB start")

	defer func() {
		if e == nil {
			os.Remove(filepaths.RunningInfoFilePath())
		}
		putils.LogTime("db_local.StopDB end")
	}()

	log.Println("[INFO] shutting down plugin manager")
	// stop the plugin manager
	// this means it may be stopped even if we fail to stop the service - that is ok - we will restart it if needed
	var pluginManagerStopError error
	if force {
		// a plugin manager that does not answer is killed
		pluginManagerStopError = pluginmanager.ForceStop()
	} else {
		pluginManagerStopError = pluginmanager.Stop()
	}
	log.Println("[INFO] shut down plugin manager")

	// stop the DB Service
	log.Println("[INFO] stopping DB Service")
	stopResult, dbStopError := stopDBService(ctx, force)
	log.Println("[INFO] stopped DB Service")

	return stopResult, error_helpers.CombineErrors(dbStopError, pluginManagerStopError)
}

func stopDBService(ctx context.Context, force bool) (StopStatus, error) {
	if force {
		// check if we have a process from another install-dir
		statushooks.SetStatus(ctx, "Checking for running instances…")
		// do not use a context that can be cancelled
		anyStopped, err := killInstanceIfAny(context.Background())
		if err != nil {
			if !anyStopped {
				// the running instances could not be listed
				return ServiceStopFailed, err
			}
			return ServiceStopTimedOut, err
		}
		if anyStopped {
			return ServiceStopped, nil
		}
		return ServiceNotRunning, nil
	}

	dbState, err := GetState()
	if err != nil {
		return ServiceStopFailed, err
	}

	if dbState == nil {
		// we do not have a info file
		// assume that the service is not running
		return ServiceNotRunning, nil
	}

	// GetStatus has made sure that the process exists
	process, err := psutils.NewProcess(int32(dbState.Pid)) //nolint:gosec // G115: dbState.Pid is persisted from an OS process ID, which never exceeds int32 range on any supported platform
	if err != nil {
		return ServiceStopFailed, err
	}

	err = doThreeStepPostgresExit(ctx, process)
	if err != nil {
		// we couldn't stop it still.
		// timeout
		return ServiceStopTimedOut, err
	}

	return ServiceStopped, nil
}

// how long each step of doThreeStepPostgresExit waits for the process to exit; variables so tests can shorten them
var (
	smartShutdownWait     = 2 * time.Second
	fastShutdownWait      = 2 * time.Second
	immediateShutdownWait = 5 * time.Second
)

/*
Postgres has three levels of shutdown:

  - SIGTERM   - Smart Shutdown	 :  Wait for children to end normally - exit self
  - SIGINT    - Fast Shutdown      :  SIGTERM children, causing them to abort current
    transations and exit - wait for children to exit -
    exit self
  - SIGQUIT   - Immediate Shutdown :  SIGQUIT children - wait at most 5 seconds,
    send SIGKILL to children - exit self immediately

Postgres recommended shutdown is to send a SIGTERM - which initiates
a Smart-Shutdown sequence.

IMPORTANT:
As per documentation, it is best not to use SIGKILL
to shut down postgres. Doing so will prevent the server
from releasing shared memory and semaphores.

Reference:
https://www.postgresql.org/docs/12/server-shutdown.html

By the time we actually try to run this sequence, we will have
checked that the service can indeed shutdown gracefully,
the sequence is there only as a backup.
*/
func doThreeStepPostgresExit(ctx context.Context, process *psutils.Process) error {
	putils.LogTime("db_local.doThreeStepPostgresExit start")
	defer putils.LogTime("db_local.doThreeStepPostgresExit end")

	var err error
	var exitSuccessful bool

	// send a SIGTERM
	err = process.SendSignal(syscall.SIGTERM)
	if err != nil {
		return err
	}
	exitSuccessful = waitForProcessExit(process, smartShutdownWait)
	if !exitSuccessful {
		// process didn't quit

		// set status, as this is taking time
		statushooks.SetStatus(ctx, "Shutting down…")

		// try a SIGINT
		err = process.SendSignal(syscall.SIGINT)
		if err != nil {
			return err
		}
		exitSuccessful = waitForProcessExit(process, fastShutdownWait)
	}
	if !exitSuccessful {
		// process didn't quit
		// desperation prevails
		err = process.SendSignal(syscall.SIGQUIT)
		if err != nil {
			return err
		}
		exitSuccessful = waitForProcessExit(process, immediateShutdownWait)
	}

	if !exitSuccessful {
		log.Println("[ERROR] Failed to stop service")
		log.Printf("[ERROR] Service Details:\n%s\n", getPrintableProcessDetails(process, 0))
		return fmt.Errorf("service shutdown timed out: could not stop process %d", process.Pid)
	}

	return nil
}

func waitForProcessExit(process *psutils.Process, waitFor time.Duration) bool {
	putils.LogTime("db_local.waitForProcessExit start")
	defer putils.LogTime("db_local.waitForProcessExit end")

	checkTimer := time.NewTicker(50 * time.Millisecond)
	timeoutAt := time.After(waitFor)

	for {
		select {
		case <-checkTimer.C:
			pEx, _ := utils.PidExists(int(process.Pid))
			if pEx {
				continue
			}
			return true
		case <-timeoutAt:
			checkTimer.Stop()
			return false
		}
	}
}

func getPrintableProcessDetails(process *psutils.Process, indent int) string {
	putils.LogTime("db_local.getPrintableProcessDetails start")
	defer putils.LogTime("db_local.getPrintableProcessDetails end")

	indentString := strings.Repeat("  ", indent)
	appendTo := []string{}

	if name, err := process.Name(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> Name: %s", indentString, name))
	}
	if cmdLine, err := process.Cmdline(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> CmdLine: %s", indentString, cmdLine))
	}
	if status, err := process.Status(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> Status: %s", indentString, status))
	}
	if cwd, err := process.Cwd(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> CWD: %s", indentString, cwd))
	}
	if executable, err := process.Exe(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> Executable: %s", indentString, executable))
	}
	if username, err := process.Username(); err == nil {
		appendTo = append(appendTo, fmt.Sprintf("%s> Username: %s", indentString, username))
	}
	if indent == 0 {
		// I do not care about the parent of my parent
		if parent, err := process.Parent(); err == nil && parent != nil {
			appendTo = append(appendTo, "", fmt.Sprintf("%s> Parent Details", indentString))
			parentLog := getPrintableProcessDetails(parent, indent+1)
			appendTo = append(appendTo, parentLog, "")
		}

		// I do not care about all the children of my parent
		if children, err := process.Children(); err == nil && len(children) > 0 {
			appendTo = append(appendTo, fmt.Sprintf("%s> Children Details", indentString))
			for _, child := range children {
				childLog := getPrintableProcessDetails(child, indent+1)
				appendTo = append(appendTo, childLog, "")
			}
		}
	}

	return strings.Join(appendTo, "\n")
}
