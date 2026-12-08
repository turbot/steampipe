package db_local

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"sort"

	filehelpers "github.com/turbot/go-kit/files"
	"github.com/turbot/go-kit/helpers"
	putils "github.com/turbot/pipe-fittings/v2/utils"
	"github.com/turbot/steampipe/v2/pkg/constants"
	"github.com/turbot/steampipe/v2/pkg/filepaths"
)

const RunningDBStructVersion = 20220411

// RunningDBInstanceInfo contains data about the running process and it's credentials
type RunningDBInstanceInfo struct {
	Pid int `json:"pid"`
	// store both resolved and user input listen addresses
	// keep the same 'listen' json tag to maintain backward compatibility
	ResolvedListenAddresses []string          `json:"listen"`
	GivenListenAddresses    []string          `json:"raw_listen"`
	Port                    int               `json:"port"`
	Invoker                 constants.Invoker `json:"invoker"`
	Password                string            `json:"password"`
	User                    string            `json:"user"`
	Database                string            `json:"database"`
	// SocketDir holds the unix socket that root connects through. Versions that did not record it put the
	// socket in the data directory.
	SocketDir     string `json:"socket_dir,omitempty"`
	StructVersion int64  `json:"struct_version"`
}

func newRunningDBInstanceInfo(cmd *exec.Cmd, listenAddresses []string, port int, databaseName string, password string, invoker constants.Invoker) *RunningDBInstanceInfo {
	resolvedListenAddresses := getListenAddresses(listenAddresses)

	dbState := &RunningDBInstanceInfo{
		Pid:                     cmd.Process.Pid,
		ResolvedListenAddresses: resolvedListenAddresses,
		GivenListenAddresses:    listenAddresses,
		Port:                    port,
		User:                    constants.DatabaseUser,
		Password:                password,
		Database:                databaseName,
		Invoker:                 invoker,
		SocketDir:               socketDirFor(filepaths.GetDataLocation()),
		StructVersion:           RunningDBStructVersion,
	}

	return dbState
}

// rootSocketDir is the directory that holds the unix socket of the running service: the one it was started with,
// which a CLI without STEAMPIPE_DATABASE_SOCKET_DIR finds too, or the data directory for a service started by a
// version that did not record it.
func (r *RunningDBInstanceInfo) rootSocketDir() string {
	if r.SocketDir != "" {
		return r.SocketDir
	}
	return filepaths.GetDataLocation()
}

// checkRootSocket is for a root connection to the running service. A service whose state file records its socket
// directory was started by a version that puts the socket there, so a missing socket was removed while it ran.
func (r *RunningDBInstanceInfo) checkRootSocket() error {
	err := checkRootSocket(r.rootSocketDir(), r.Port)
	if r.SocketDir != "" && errors.Is(err, errStartedByOlderVersion) {
		return fmt.Errorf("%w: %s was removed while the service ran, as a logout can remove $XDG_RUNTIME_DIR. Run `steampipe service stop`, then try again", errRootSocketGone, rootSocketPath(r.SocketDir, r.Port))
	}
	return err
}

func getListenAddresses(listenAddresses []string) []string {
	addresses := []string{}

	if slices.Contains(listenAddresses, "localhost") {
		loopAddrs, err := putils.LocalLoopbackAddresses()
		if err != nil {
			return nil
		}
		addresses = loopAddrs
	}

	if slices.Contains(listenAddresses, "*") {
		// remove the * wildcard, we want to replace that with the actual addresses
		listenAddresses = helpers.RemoveFromStringSlice(listenAddresses, "*")
		loopAddrs, err := putils.LocalLoopbackAddresses()
		if err != nil {
			return nil
		}
		publicAddrs, err := putils.LocalPublicAddresses()
		if err != nil {
			return nil
		}
		addresses = slices.Concat(loopAddrs, publicAddrs)
	}

	// now add back the listenAddresses to address arguments where the interface addresses were sent
	addresses = append(addresses, listenAddresses...)
	addresses = helpers.StringSliceDistinct(addresses)

	// sort locals to the top
	sort.SliceStable(addresses, func(i, j int) bool {
		locals := []string{
			"127.0.0.1",
			"::1",
			"localhost",
		}
		return !slices.Contains(locals, addresses[j])
	})

	return addresses
}

func (r *RunningDBInstanceInfo) MatchWithGivenListenAddresses(listenAddresses []string) bool {
	// make a clone of the slices - we don't want to modify the original data in the subsequent sort
	left := slices.Clone(r.GivenListenAddresses)
	right := slices.Clone(listenAddresses)

	// sort both of them
	slices.Sort(left)
	slices.Sort(right)

	return slices.Equal(left, right)
}

func (r *RunningDBInstanceInfo) Save() error {
	// set struct version
	r.StructVersion = RunningDBStructVersion

	content, err := json.MarshalIndent(r, "", "  ") //nolint:gosec // G117: this file is where steampipe intentionally persists the running instance's connection password so it can reconnect later; narrowed to 0600 below
	if err != nil {
		return err
	}
	path := filepaths.RunningInfoFilePath()
	// os.WriteFile only sets the mode of a new file - first narrow a file that
	// an older version created as 0644, before the password is written to it
	if err := os.Chmod(path, 0600); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.WriteFile(path, content, 0600)
}

func (r *RunningDBInstanceInfo) String() string {
	writeBuffer := bytes.NewBufferString("")
	jsonEncoder := json.NewEncoder(writeBuffer)

	// redact the password from the string, so that it doesn't get printed
	// this should not affect the state file, since we use a json.Marshal there
	p := r.Password
	r.Password = "XXXX-XXXX-XXXX"

	jsonEncoder.SetIndent("", "")
	err := jsonEncoder.Encode(r) //nolint:gosec // G117: r.Password is overwritten with a redacted placeholder above and restored below, so this encode never marshals the real password
	if err != nil {
		log.Printf("[TRACE] Encode failed: %v\n", err)
	}
	r.Password = p
	return writeBuffer.String()
}

func loadRunningInstanceInfo() (*RunningDBInstanceInfo, error) {
	putils.LogTime("db.loadRunningInstanceInfo start")
	defer putils.LogTime("db.loadRunningInstanceInfo end")

	if !filehelpers.FileExists(filepaths.RunningInfoFilePath()) {
		return nil, nil
	}

	fileContent, err := os.ReadFile(filepaths.RunningInfoFilePath())
	if err != nil {
		return nil, err
	}
	var info = new(RunningDBInstanceInfo)
	err = json.Unmarshal(fileContent, info)
	if err != nil {
		log.Printf("[TRACE] failed to unmarshal database state file %s: %s\n", filepaths.RunningInfoFilePath(), err.Error())
		return nil, nil
	}
	return info, nil
}

func removeRunningInstanceInfo() error {
	return os.Remove(filepaths.RunningInfoFilePath())
}
