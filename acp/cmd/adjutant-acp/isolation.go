// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/check"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/handinreport"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
	"github.com/Work-Fort/Adjutant/acp/internal/toolsock"
)

// isolation is the result of the startup privilege drop (design wi_b3fc4cb1
// §3). Dropped is false when the runner did not start as root.
var isolation privdrop.Result

// selfExe is the runner binary, resolved before the drop: after it the runner
// is not dumpable, so a tool child cannot exec /proc/self/exe.
var selfExe string

// toolStateDir is where the folders of the provider CLIs are after the drop
// (/state/claude, /state/gemini, /state/copilot): the state directory of the
// tool user. "" without a drop, when runner and tools share one.
var toolStateDir string

// defaultToolStateDir is the tool user's state directory in the images.
const defaultToolStateDir = "/state"

// agentStateDir is the state directory that holds the provider CLIs' folders.
func agentStateDir(cfg config.Config) string {
	if toolStateDir != "" {
		return toolStateDir
	}
	return cfg.StateDir
}

// providerDirEnv are the settings of the provider CLIs' config folders, with
// their default names under the state directory (config.Load).
var providerDirEnv = [][2]string{
	{"ADJUTANT_CLAUDE_CONFIG_DIR", "claude"},
	{"ADJUTANT_GEMINI_DIR", "gemini"},
	{"ADJUTANT_COPILOT_CONFIG_DIR", "copilot"},
}

// keepProviderDirs pins the provider CLIs' folders to the tool user's state
// directory before runner state moves away from it, and returns that directory.
// The CLIs run as the tool user, which owns these folders (1000:1000, 0700) and
// cannot enter the runner's home. An operator's own setting stays.
func keepProviderDirs(oldState string) string {
	state := filepath.Clean(oldState)
	if within(state, privdrop.Home) {
		state = defaultToolStateDir // only runner state is mounted there
	}
	for _, d := range providerDirEnv {
		if strings.TrimSpace(os.Getenv(d[0])) == "" {
			os.Setenv(d[0], filepath.Join(state, d[1]))
		}
	}
	return state
}

// runnerFlags are the command line of the runner.
type runnerFlags struct {
	authKeeper, guardBash, check *bool
	workItem, flowInstance       *string
	checkTimeout                 *time.Duration
}

func newRunnerFlags() (*flag.FlagSet, runnerFlags) {
	fs := flag.NewFlagSet("adjutant-acp", flag.ContinueOnError)
	return fs, runnerFlags{
		authKeeper:   fs.Bool("auth-keeper", false, "run single-writer OAuth credential keeper instead of ACP worker"),
		guardBash:    fs.Bool("guard-bash", false, "run the Bash guardrail hook (Claude Code PreToolUse, Copilot CLI preToolUse or agy PreToolUse) on stdin and exit"),
		workItem:     fs.String("work-item", "", "run one-shot ephemeral worker for this Flow work item id (overrides FLOW_WORK_ITEM_ID)"),
		flowInstance: fs.String("flow-instance", "", "Flow instance id for --work-item (overrides FLOW_INSTANCE_ID)"),
		check:        fs.Bool(check.Command, false, "test the agent and its provider with one tiny prompt, print the result as JSON and exit"),
		checkTimeout: fs.Duration("check-timeout", check.DefaultTimeout, "time limit for --check in total"),
	}
}

// keeperRequested reports whether run will be a sign-in keeper. It parses the
// flags and ADJUTANT_AUTH_KEEPER the way run does; run refuses to go on if it
// still comes to another answer (checkStartMode).
func keeperRequested(args []string, getenv func(string) string) bool {
	if len(args) > 0 && args[0] == check.Command {
		return false
	}
	fs, f := newRunnerFlags()
	fs.SetOutput(io.Discard)
	if fs.Parse(args) != nil || *f.check || *f.guardBash {
		return false
	}
	return *f.authKeeper || config.AuthKeeperFromEnv(getenv)
}

// startedAsToolUser is set when becomeToolUser changed the process.
var startedAsToolUser bool

// becomeToolUser turns a root process into the tool user for good (1000:1000, no
// groups, no capabilities, no_new_privs), before it reads any configuration or
// starts a program. Only the standalone sign-in keeper and `models` do this: they
// run no agent and no tools, only provider CLIs in folders of their own, which
// the CLIs must be able to enter. Their state stays where it is. After an error
// the process must exit.
func becomeToolUser() error {
	if geteuid() != 0 {
		return nil
	}
	if err := privdrop.DropAll(spawn.ToolUID, spawn.ToolGID); err != nil {
		return fmt.Errorf("%s: %w", privdrop.FailureNote, err)
	}
	startedAsToolUser = true
	return nil
}

// geteuid is a seam for tests.
var geteuid = os.Geteuid

// checkStartMode refuses a keeper that dropped like a runner, and a runner that
// dropped like a keeper.
func checkStartMode(keeper bool) error {
	switch {
	case keeper && isolation.Dropped:
		return errors.New("a sign-in keeper was started as a runner")
	case !keeper && startedAsToolUser:
		return errors.New("a runner was started as a sign-in keeper")
	}
	return nil
}

// isHelper reports whether args name an internal helper of the runner. Helpers
// are for the tool user; main refuses to run one as root.
func isHelper(args []string) bool {
	return len(args) > 1 && strings.HasPrefix(args[1], "__adjutant-")
}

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
	backupState := strings.TrimSpace(os.Getenv("ADJUTANT_STATE_DIR"))
	if backupState == "" {
		backupState = "/state"
	}
	claudeBackupState = backupState
	prepareClaudeBackupDir(backupState)
	prepareToolSocketDir()
	isolation = privdrop.Setup()
	if isolation.Err != nil {
		spawn.Block(isolation.Err)
		log.Printf("adjutant-acp: %s: %v", privdrop.FailureNote, isolation.Err)
		return
	}
	if !isolation.Capture {
		log.Printf("adjutant-acp: trace capability absent or invalid; trace capture is off")
	}
	oldState := strings.TrimSpace(os.Getenv("ADJUTANT_STATE_DIR"))
	if oldState == "" {
		oldState = "/state"
	}
	newState := filepath.Join(privdrop.Home, "state")
	toolStateDir = keepProviderDirs(oldState)
	if selfExe != "" {
		toolfs.Use(toolStarter)
	}
	if toolDirReady {
		network.UseToolDir(toolsock.DefaultDir)
	}
	// Only names tools never inherit (spawn sets HOME for tools itself). XDG_*
	// stays as it is: tools inherit it, and runner helpers get their own from
	// spawn.RunnerEnv.
	for k, v := range map[string]string{"HOME": privdrop.Home, "TMPDIR": privdrop.TmpDir, "ADJUTANT_STATE_DIR": newState} {
		os.Setenv(k, v)
	}
	if err := os.MkdirAll(newState, 0o700); err != nil {
		log.Printf("adjutant-acp: runner state directory: %v", err)
		return
	}
	if filepath.Clean(oldState) == newState || selfExe == "" {
		return
	}
	kept, err := privdrop.Migrate(privdrop.ToolReader(context.Background(), toolStarter, oldState), newState)
	if err != nil {
		log.Printf("adjutant-acp: state migration: %v", err)
	}
	log.Printf("adjutant-acp: state migration kept %d file(s)", len(kept))
}

// toolStarter starts the runner binary as a spawn.Tool helper.
func toolStarter(ctx context.Context, args ...string) *exec.Cmd {
	return spawn.Tool(ctx, selfExe, args, spawn.Options{Dir: "/"})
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
			Logf:     func(f string, a ...any) { log.Printf("adjutant-acp: "+f, a...) },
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
		log.Printf("adjutant-acp: teardown unclean: %d tool process(es) left", left)
	}
}
