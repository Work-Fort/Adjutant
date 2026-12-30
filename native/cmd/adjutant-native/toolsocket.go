// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log"
	"os"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// toolDirReady is set when the split-UID tool socket directory was prepared as
// root before the privilege drop.
var toolDirReady bool

// prepareToolSocketDir runs as root before privdrop.Setup: it creates
// /run/adjutant-tools owned runner:tool-group with mode 02750, so the socket
// the runner creates after the drop inherits the tool group (no CAP_CHOWN).
func prepareToolSocketDir() {
	if os.Geteuid() != 0 || os.Getenv(toolsock.EnvPath) != "" {
		return
	}
	if err := toolsock.PrepareDir(toolsock.DefaultDir, privdrop.RunnerUID, spawn.ToolGID); err != nil {
		log.Printf("adjutant-native: tool socket directory: %v", err)
		return
	}
	toolDirReady = true
}

// gitHelperDir is where the git askpass helper goes. git runs as the tool
// user, so in a split-UID run the helper cannot live in the runner's private
// state directory: it goes in the tool socket directory (runner:tool-group
// 02750), which tools can read and run from but not write. The helper holds
// only the token file's path, never the token.
func gitHelperDir(stateDir string) string {
	if isolation.Dropped && isolation.Err == nil && toolDirReady && os.Getenv(toolsock.EnvPath) == "" {
		return toolsock.DefaultDir
	}
	return stateDir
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
