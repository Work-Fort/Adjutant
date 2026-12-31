// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

// TestMain lets the tests run the Bash guard hook the runner configures, which
// is this binary with --guard-bash.
func TestMain(m *testing.M) {
	startDevices = noDevices
	// The fake agents and tools read their FAKE_* settings from the
	// environment, which spawn.Tool would otherwise leave out.
	spawn.AllowPrefixForTesting("FAKE_")
	if os.Getenv(runMainEnv) != "" { // see runAsAdjutant
		main()
	}
	toolfs.RunHelper(os.Args)       // see useFileHelper
	privdrop.RunHelper(os.Args)     // the old-state reader and the reaper,
	claudebackup.RunHelper(os.Args) // and the backup's reader, after a real drop (rootstart_test.go)
	drain.RunHelper(os.Args)        // the lister of credential refs (refs_root_test.go)
	if len(os.Args) == 2 && os.Args[1] == "--guard-bash" {
		os.Exit(run())
	}
	// What the worker running these tests has: the tests set their own.
	for _, k := range []string{"ALLOT_ACCOUNT", "ALLOT_PROVIDER", "ADJUTANT_DISPATCH_PROFILE_JSON", "CLAUDE_CODE_AUTO_COMPACT_WINDOW", "SHARKFIN_SENDER_METADATA_FILE", "FLOW_HOLD_TARGET", "ADJUTANT_RUNTIME_SWITCH_FILE"} {
		_ = os.Unsetenv(k)
	}
	// Credentials of the host never reach the tests, and a test that does not
	// set its own sign-in share, secrets or state folder gets an empty temp
	// one instead of the host's (/run/workfort-auth, /run/secrets, /state or
	// whatever the worker running the tests has set).
	for _, k := range []string{"HIVE_TOKEN", "HIVE_TOKEN_FILE", "ANTHROPIC_API_KEY", "ANTHROPIC_API_KEY_FILE", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "COPILOT_GITHUB_TOKEN", "ADJUTANT_COPILOT_GITHUB_TOKEN_FILE", "GH_TOKEN", "GITHUB_TOKEN"} {
		_ = os.Unsetenv(k)
	}
	root, err := os.MkdirTemp("", "adjutant-acp-test-")
	if err != nil {
		panic(err)
	}
	for k, dir := range map[string]string{"ADJUTANT_AUTH_SHARE_DIR": "auth", "ADJUTANT_SECRETS_DIR": "secrets", "ADJUTANT_STATE_DIR": "state"} {
		_ = os.MkdirAll(filepath.Join(root, dir), 0o700)
		_ = os.Setenv(k, filepath.Join(root, dir))
	}
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

const (
	warningNoGit = "About 1 minute left before this worker is stopped. Deliver your work now, the way the work item says: everything left in this VM is lost. Hand in only if the work is done."
	wrapupNoGit  = "Time is up. Deliver what you have now, the way the work item says, and say in one or two sentences what is left. Do not hand in."
)

// writerEnv is the environment of a worker on a template without git, plus
// extra.
func writerEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"FLOW_WORKING_STEP":       "stp_tw_in_progress",
		"FLOW_HAND_IN_TRANSITION": " trn_tw_hand_in ",
		"FLOW_WORKER_OUTPUT":      "none",
		"FAKE_HAND_IN_STEP":       "stp_tw_review",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func requireNoGitWords(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		for _, bad := range []string{"trn_df_review", "combine_branch", "publish_gate", "push", "branch", "ommit", "Combine", "mise run"} {
			if strings.Contains(text, bad) {
				t.Errorf("the text has %q:\n%s", bad, text)
			}
		}
	}
}

var badTemplates = map[string]map[string]string{
	"must be git or none":                    {"FLOW_WORKER_OUTPUT": "files"},
	"requires FLOW_HAND_IN_TRANSITION":       {"FLOW_WORKER_OUTPUT": "none"},
	"config error: FLOW_WORKING_STEP=":       {"FLOW_WORKING_STEP": "stp x"},
	"config error: FLOW_HAND_IN_TRANSITION=": {"FLOW_HAND_IN_TRANSITION": "trn_x;true"},
}

func setStep(t *testing.T, h workerHarness, step string) {
	t.Helper()
	writeFile(t, h.root, "step", step+"\n")
}

func TestWorkerWithoutGit(t *testing.T) {
	h := newWorkerHarness(t, "second", writerEnv(nil))
	setStep(t, h, "stp_tw_in_progress")
	prompts := requireWorker(t, h, 0, 2, "ok ok", "handed in (step stp_tw_in_progress -> stp_tw_review); exiting")
	requireNoGitWords(t, prompts...)
	for _, want := range []string{"Build the widget.", "There is no git repository for this item.", "flow items transition wi_e2e --transition trn_tw_hand_in`", "finish by handing it in"} {
		if !strings.Contains(prompts[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompts[0])
		}
	}
	if !strings.Contains(prompts[1], "reminder 1 of 5") || !strings.Contains(prompts[1], "--transition trn_tw_hand_in`") {
		t.Errorf("reminder: %s", prompts[1])
	}
}

// The item reaches the working step only after the worker has started.
func TestWorkerStartedBeforeTheWorkingStep(t *testing.T) {
	h := newWorkerHarness(t, "triage", writerEnv(nil))
	setStep(t, h, "stp_tw_triage")
	requireWorker(t, h, 0, 2, "ok ok", "handed in (step stp_tw_triage -> stp_tw_review); exiting")
}

func TestWorkerTimeLimitWithoutGit(t *testing.T) {
	h := newWorkerHarness(t, "idle", writerEnv(map[string]string{"ADJUTANT_WORKER_TIMEOUT": "5s", "ADJUTANT_WORKER_WRAPUP": "2s"}))
	limits := fakeWorkerLimits(t)
	limits.onPrompt(t, h, map[int]func(){1: limits.warn, 2: limits.end})
	setStep(t, h, "stp_tw_in_progress")
	work, bare := gitWorkspace(t, h)
	writeFile(t, work, "a.txt", "changed\n")
	code, prompts, logs := runWorkerE2E(t, h)
	if code != 1 || len(prompts) != 3 || !strings.Contains(prompts[1], warningNoGit) || !strings.Contains(prompts[2], wrapupNoGit) {
		t.Fatalf("exit code %d, prompts:\n%s\nlog:\n%s", code, strings.Join(prompts, "\n"), logs)
	}
	requireNoGitWords(t, prompts...)
	if strings.Contains(logs, "wip ") || strings.Contains(logs, "No git push") {
		t.Errorf("log:\n%s", logs)
	}
	if out := gitRun(t, bare, "branch", "--list", "wip/*"); out != "" {
		t.Errorf("pushed: %s", out)
	}
}

// The hook runs in a process of its own, started by the agent.
func TestWorkerHookHoldsConfiguredHandIn(t *testing.T) {
	h := newFollowHarness(t, "guard", writerEnv(nil))
	setStep(t, h.workerHarness, "stp_tw_in_progress")
	code, prompts, logs := runWorkerE2E(t, h.workerHarness)
	if code != 0 || len(prompts) != 1 {
		t.Fatalf("exit code %d after %d prompts; log:\n%s", code, len(prompts), logs)
	}
	got := strings.Split(strings.TrimSuffix(readLog(t, h.promptLog+".guard"), "\n"), "\n")
	if len(got) != 3 || got[0] != "trn_df_review: " || !strings.Contains(got[1], "held this hand-in") || !strings.Contains(got[1], "#adjutant#11") || got[2] != "trn_tw_hand_in: " {
		t.Errorf("answers of the hook:\n%s\nlog:\n%s", strings.Join(got, "\n"), logs)
	}
	h.assertFollowerStopped(t)
}

func TestWorkerTemplateErrorsExitTwo(t *testing.T) {
	for want, env := range badTemplates {
		h := newWorkerHarness(t, "ok", env)
		code, prompts, logs := runWorkerE2E(t, h)
		if code != 2 || len(prompts) != 0 || !strings.Contains(logs, want) {
			t.Errorf("%s: exit code %d after %d prompts; log:\n%s", want, code, len(prompts), logs)
		}
		if _, err := os.Stat(filepath.Join(h.root, "flow.log")); err == nil {
			t.Errorf("%s: the item was fetched", want)
		}
	}
}
