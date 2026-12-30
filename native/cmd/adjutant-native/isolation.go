// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/handinreport"
	"github.com/Work-Fort/Adjutant/native/internal/network"
	"github.com/Work-Fort/Adjutant/native/internal/privdrop"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// isolation is the result of the startup privilege drop (design wi_b3fc4cb1
// §3). Dropped is false when the runner did not start as root.
var isolation privdrop.Result

// selfExe is the runner binary, resolved before the drop: after it the runner
// is not dumpable, so a tool child cannot exec /proc/self/exe.
var selfExe string

// setupIsolation runs once at the start of the runner, before it starts
// goroutines that do work. As root it drops to the runner identity, moves
// runner state to /var/lib/adjutant and migrates the old state through the
// tool-identity reader. A failed drop or self-check blocks every tool spawn.
func setupIsolation() {
	if os.Geteuid() != 0 {
		return
	}
	if exe, err := os.Executable(); err == nil {
		selfExe = exe
	}
	prepareToolSocketDir()
	isolation = privdrop.Setup()
	if isolation.Err != nil {
		spawn.Block(isolation.Err)
		log.Printf("adjutant-native: %s: %v", privdrop.FailureNote, isolation.Err)
		return
	}
	if !isolation.Capture {
		log.Printf("adjutant-native: trace capability absent or invalid; trace capture is off")
	}
	oldState := config.StateDirFromEnv(os.Getenv)
	newState := filepath.Join(privdrop.Home, "state")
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
	if filepath.Clean(oldState) == newState || selfExe == "" {
		return
	}
	kept, err := privdrop.Migrate(privdrop.ToolReader(context.Background(), toolStarter, oldState), newState)
	if err != nil {
		log.Printf("adjutant-native: state migration: %v", err)
	}
	log.Printf("adjutant-native: state migration kept %d file(s)", len(kept))
}

// toolStarter starts the runner binary as a spawn.Tool helper.
func toolStarter(ctx context.Context, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, "/", spawn.ToolEnv(), selfExe, args...)
}

// isolationFailed reports a failed drop to Flow (as a comment on the work
// item, through the runner's own flow helper) and tells run to stop.
func isolationFailed() bool {
	if isolation.Err == nil {
		return false
	}
	if item := strings.TrimSpace(os.Getenv("FLOW_WORK_ITEM_ID")); item != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		flowBin := strings.TrimSpace(os.Getenv("ADJUTANT_FLOW_BIN"))
		if flowBin == "" {
			flowBin = "flow"
		}
		handinreport.New(handinreport.Options{
			FlowBin:  flowBin,
			ItemID:   item,
			Attempts: 3,
			Interval: 2 * time.Second,
			Logf:     func(f string, a ...any) { log.Printf("adjutant-native: "+f, a...) },
		}).Deliver(ctx, "Hand-in notes: "+privdrop.FailureNote+"\n\nThe runner could not drop privileges or the self-check failed, so no tool was started. Flow keeps the isolation status unverified.\n")
	}
	return true
}

// teardownIsolation runs the reaper once the runner is done: as the tool
// identity it kills every tool process until /proc shows none (at most 10
// passes) and logs only a count.
func teardownIsolation() {
	if !isolation.Dropped || isolation.Err != nil || selfExe == "" {
		return
	}
	if clean, left := privdrop.Reaper(context.Background(), toolStarter); !clean {
		log.Printf("adjutant-native: teardown unclean: %d tool process(es) left", left)
	}
}
