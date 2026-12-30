// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"
	"os"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolsock"
)

// toolDirReady is set when the split-UID tool socket directory was prepared as
// root before the privilege drop.
var toolDirReady bool

// prepareToolSocketDir runs as root before privdrop.Setup: it creates
// /run/adjutant-tools owned runner:tool-group with mode 02750, so the socket
// the runner creates after the drop inherits the tool group (no CAP_CHOWN).
// It is prepared even when ADJUTANT_TOOLS_SOCKET names another socket path,
// because the directory also holds the files tools must read (git askpass
// helper, sender metadata, hand-in report, company CA bundle) and the hand-in
// socket.
func prepareToolSocketDir() {
	if os.Geteuid() != 0 {
		return
	}
	if err := toolsock.PrepareDir(toolsock.DefaultDir, privdrop.RunnerUID, spawn.ToolGID); err != nil {
		log.Printf("adjutant-acp: tool socket directory: %v", err)
		return
	}
	toolDirReady = true
}

// toolHelperDir is where the runner puts files that tools (running as the
// tool user) must read: the git askpass helper, the Sharkfin sender metadata,
// the hand-in report and the hand-in socket of the Bash guard hook. In a split-UID run they cannot live in the runner's
// private state directory: they go in the tool socket directory
// (runner:tool-group 02750), which tools can read but not write. It does not
// depend on ADJUTANT_TOOLS_SOCKET, which serveToolSocket sets once the socket
// is open.
func toolHelperDir(stateDir string) string {
	if splitToolDir() {
		return toolsock.DefaultDir
	}
	return stateDir
}

// toolFileMode is the mode of runner-written files that tools read: group
// readable in a split-UID run (the setgid tool directory gives them the tool
// group), private otherwise.
func toolFileMode() os.FileMode {
	if splitToolDir() {
		return 0o640
	}
	return 0o600
}

func splitToolDir() bool {
	return isolation.Dropped && isolation.Err == nil && toolDirReady
}

// serveToolSocket opens the tool-only socket with only the given handlers
// (cron, and bg in native). In split-UID mode only the tool UID may connect;
// otherwise only the runner's own UID. The path is exported to tools through
// ADJUTANT_TOOLS_SOCKET, so clients never guess and never fall back to the
// drain socket.
func serveToolSocket(cfg config.Config, handlers map[string]toolsock.Handler) (*toolsock.Server, error) {
	split := isolation.Dropped && isolation.Err == nil
	opts := toolsock.Options{
		Path:        toolsock.ServerPath(os.Getenv, split, cfg.StateDir),
		AllowedUIDs: []int{os.Geteuid()},
		OwnerUID:    os.Geteuid(),
		OwnerGID:    -1,
		Handlers:    handlers,
		Logf:        log.Printf,
	}
	if split {
		opts.AllowedUIDs = []int{spawn.ToolUID}
		opts.OwnerUID, opts.OwnerGID = privdrop.RunnerUID, spawn.ToolGID
		// The directory must be runner:tool-group 02750 and the socket
		// runner:tool-group 0660, also for an explicit path (which the
		// operator prepares; it is verified, not trusted).
		opts.RequireSplitDir = true
		if os.Getenv(toolsock.EnvPath) == "" && !toolDirReady {
			return nil, os.ErrNotExist
		}
	} else {
		opts.MakeDir = true
	}
	srv, err := toolsock.Serve(opts)
	if err != nil {
		return nil, err
	}
	os.Setenv(toolsock.EnvPath, srv.Path())
	return srv, nil
}
