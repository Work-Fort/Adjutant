// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
	"github.com/Work-Fort/Adjutant/native/internal/usagelog"
)

// isolation is the result of the startup privilege drop (design wi_b3fc4cb1
// §3). Dropped is false when the runner did not start as root.
var isolation privdrop.Result

// selfExe is the runner binary, resolved before the drop: after it the runner
// is not dumpable, so a tool child cannot exec /proc/self/exe.
var selfExe string

// toolStateDir is the state directory of the tool user after the drop: it holds
// the usage and limit logs, and the prompt_done hook gets it. "" without a
// drop, when runner and tools share one.
var toolStateDir string

// defaultToolStateDir is the tool user's state directory in the images.
const defaultToolStateDir = "/state"

// agentStateDir is the state directory that the tool user can use.
func agentStateDir(cfg config.Config) string {
	if toolStateDir != "" {
		return toolStateDir
	}
	return cfg.StateDir
}

// toolStateDirFrom returns the tool user's state directory, given the one the
// runner was started with.
func toolStateDirFrom(oldState string) string {
	state := filepath.Clean(oldState)
	if state == privdrop.Home || strings.HasPrefix(state, privdrop.Home+"/") {
		return defaultToolStateDir // only runner state is mounted there
	}
	return state
}

// newUsageLog returns the token usage and plan limit log in the tool user's
// state directory, where the prompt_done hook reads it. After the drop a helper
// writes it as the tool user.
func newUsageLog(cfg config.Config, model string, logf func(string, ...any)) *usagelog.Log {
	l := usagelog.New(agentStateDir(cfg), cfg.Provider, cfg.Account, model, logf)
	if isolation.Dropped {
		l.UseHelper(toolStarter)
	}
	return l
}

// setupIsolation runs once at the start of the runner, before it starts
// goroutines that do work. As root it drops to the runner identity, moves
// runner state to /var/lib/adjutant and migrates the old state through the
// tool-identity reader. After a failed drop or self-check no program starts.
func setupIsolation() {
	if os.Geteuid() != 0 {
		return
	}
	exe, err := os.Executable()
	if err != nil { // no helper could run as the tool user
		isolationError(fmt.Errorf("find the runner binary: %w", err))
		return
	}
	selfExe = exe
	prepareToolSocketDir()
	isolation = privdrop.Setup()
	if isolation.Err != nil {
		isolationError(isolation.Err)
		return
	}
	if !isolation.Capture {
		log.Printf("adjutant-native: trace capability absent or invalid; trace capture is off")
	}
	oldState := config.StateDirFromEnv(os.Getenv)
	newState := filepath.Join(privdrop.Home, "state")
	toolStateDir = toolStateDirFrom(oldState)
	if toolDirReady {
		network.UseToolDir(toolsock.DefaultDir) // tools need the company CA bundle, too
	}
	// Only names tools never inherit (spawn sets HOME for tools itself). XDG_*
	// stays as it is: tools inherit it, and runner helpers get their own from
	// spawn.RunnerEnv.
	for k, v := range map[string]string{"HOME": privdrop.Home, "TMPDIR": privdrop.TmpDir, "ADJUTANT_STATE_DIR": newState} {
		os.Setenv(k, v)
	}
	if err := os.MkdirAll(newState, 0o700); err != nil {
		log.Printf("adjutant-native: runner state directory: %v", err)
		return
	}
	if filepath.Clean(oldState) == newState {
		return
	}
	kept, ran, err := privdrop.MigrateOnce(privdrop.ToolReader(context.Background(), toolStarter, oldState), newState)
	if err != nil {
		log.Printf("adjutant-native: state migration: %v", err)
	}
	if ran {
		log.Printf("adjutant-native: state migration kept %d file(s)", len(kept))
	}
}

// isolationError records a failed drop: from here on no program starts.
func isolationError(err error) {
	isolation.Err = err
	spawn.Block(err)
	log.Printf("adjutant-native: %s: %v", privdrop.FailureNote, err)
}

// toolStarter starts the runner binary as a spawn.Tool helper.
func toolStarter(ctx context.Context, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, "/", spawn.ToolEnv(), selfExe, args...)
}

// extraScanRefs lists the mounted credential refs that only the tool user can
// read, for the drain status. It is nil without the UID split: then the runner
// reads everything itself.
func extraScanRefs(logf func(string, ...any)) func(authDir, secretsDir string) (authRefs, secretRefs []string) {
	if !isolation.Dropped || isolation.Err != nil || selfExe == "" {
		return nil
	}
	return drain.ToolScan(toolStarter, logf)
}

// isolationFailed tells run to stop after a failed drop. Nothing is started, not
// even to report it: the process may still be root or have only part of its new
// identity. Whoever started the runner sees the log line and exit code 1.
func isolationFailed() bool {
	if isolation.Err == nil {
		return false
	}
	log.Printf("adjutant-native: %s: the runner stops without starting any program", privdrop.FailureNote)
	return true
}

// teardownIsolation runs the reaper once the runner is done: as the tool
// identity it kills every tool process until /proc shows none (at most 10
// passes) and logs only a count.
func teardownIsolation() {
	if !isolation.Dropped || isolation.Err != nil {
		return
	}
	if clean, left := privdrop.Reaper(context.Background(), toolStarter); !clean {
		log.Printf("adjutant-native: teardown unclean: %d tool process(es) left", left)
	}
}
