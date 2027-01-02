// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/claudebackup"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/privdrop"
	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
	"github.com/Work-Fort/Adjutant/acp/internal/toolsock"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

const rootStartChildEnv = "ADJUTANT_ROOT_START_CHILD"

// TestRootStartKeepsProviderFolders does the real root start: the runner drops
// to 999:999 and still manages the provider folders of the tool user. It changes
// /var/lib/adjutant and /run/adjutant-tools, so it runs only as root with
// ADJUTANT_ROOT_TEST=1, on a disposable machine (CI, a Nexus job).
func TestRootStartKeepsProviderFolders(t *testing.T) {
	if os.Getenv(rootStartChildEnv) != "" {
		rootStartChild(t)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	state, err := os.MkdirTemp("/tmp", "adjutant-root-start-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	share := filepath.Join(state, "share")
	for _, d := range []string{state, share, filepath.Join(state, "claude"), filepath.Join(state, "gemini"), filepath.Join(state, "copilot"), filepath.Join(state, "grok")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(d, spawn.ToolUID, spawn.ToolGID); err != nil {
			t.Fatal(err)
		}
	}
	// As today on persistent VMs: the shared sign-in is the tool user's alone.
	cred := filepath.Join(share, ".credentials.json")
	if err := os.WriteFile(cred, []byte(`{"claudeAiOauth":{"accessToken":"dummy"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(cred, spawn.ToolUID, spawn.ToolGID); err != nil {
		t.Fatal(err)
	}
	// Runner state from before the split.
	watched := filepath.Join(state, "sharkfin-watch.state")
	if err := os.WriteFile(watched, []byte("4711\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(watched, spawn.ToolUID, spawn.ToolGID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRootStartKeepsProviderFolders$", "-test.v")
	cmd.Env = append(os.Environ(), rootStartChildEnv+"="+state)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// TestRootStartStateDrive starts twice as root with one state drive: runner state
// is in a folder there that the tool user cannot enter, survives the restart, and
// `adjutant drain` run as root finds the socket. Same conditions as
// TestRootStartKeepsProviderFolders.
func TestRootStartStateDrive(t *testing.T) {
	if state := os.Getenv(rootStartChildEnv); state != "" {
		rootStateDriveChild(t, state)
		return
	}
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	state, err := os.MkdirTemp("/tmp", "adjutant-root-state-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	old := filepath.Join(state, "sharkfin-watch.state")
	if err := errors.Join(os.Chmod(state, 0o755), os.WriteFile(old, []byte("1\n"), 0o600),
		os.Chown(state, spawn.ToolUID, spawn.ToolGID), os.Chown(old, spawn.ToolUID, spawn.ToolGID)); err != nil {
		t.Fatal(err)
	}
	for _, boot := range []string{"first", "second"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRootStartStateDrive$", "-test.v")
		cmd.Env = append(os.Environ(), rootStartChildEnv+"="+state, "ADJUTANT_STATE_DIR="+state, "ADJUTANT_DRAIN_SOCKET=", "ROOT_STATE_BOOT="+boot)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		// The child serves the socket until its stdin ends.
		t.Setenv("ADJUTANT_STATE_DIR", state)
		t.Setenv("ADJUTANT_DRAIN_SOCKET", "")
		found := false
		for end := time.Now().Add(20 * time.Second); !found && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			code, status, _ := drainCLI("--status")
			found = code == 0 && status == "running"
		}
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil || !found {
			t.Fatalf("%s boot: %v, drain found the runner: %v\n%s", boot, err, found, out.String())
		}
	}
}

func rootStateDriveChild(t *testing.T, state string) {
	t.Setenv("ADJUTANT_STATE_DIR", state) // TestMain replaced it
	setupIsolation()
	dir := filepath.Join(state, drain.StateDriveDir)
	if !isolation.Dropped || isolation.Err != nil || os.Getenv("ADJUTANT_STATE_DIR") != dir {
		t.Fatalf("%+v, state in %s", isolation, os.Getenv("ADJUTANT_STATE_DIR"))
	}
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st := info.Sys().(*syscall.Stat_t); st.Uid != privdrop.RunnerUID || st.Gid != privdrop.RunnerGID || info.Mode().Perm() != 0o700 {
		t.Errorf("%d:%d %v", st.Uid, st.Gid, info.Mode())
	}
	cursor, want := filepath.Join(dir, "sharkfin-watch.state"), "1\n" // migrated
	if os.Getenv("ROOT_STATE_BOOT") == "second" {
		want = "2\n" // of the first boot
	}
	if got, err := os.ReadFile(cursor); err != nil || string(got) != want {
		t.Errorf("cursor %q %v, want %q", got, err, want)
	}
	if err := os.WriteFile(cursor, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := drain.Serve(drain.SocketPath(os.Getenv), drain.NewController(drain.Options{AuthShareDir: "/none", SecretsDir: "/none"}), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	for _, script := range []string{`ls "$D"`, `cat "$D/sharkfin-watch.state"`, `echo x > "$D/x"`, `rm -rf "$D"; test ! -e "$D"`} {
		if out, err := spawn.Tool(t.Context(), "/bin/sh", []string{"-c", script}, spawn.Options{Dir: "/", Env: []string{"D=" + dir}}).CombinedOutput(); err == nil {
			t.Errorf("the tool user can: %s: %s", script, out)
		}
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func rootStartChild(t *testing.T) {
	state := os.Getenv(rootStartChildEnv)
	for _, k := range []string{"ADJUTANT_CLAUDE_CONFIG_DIR", "ADJUTANT_GEMINI_DIR", "ADJUTANT_COPILOT_CONFIG_DIR", toolsock.EnvPath} {
		_ = os.Unsetenv(k)
	}
	t.Setenv("ADJUTANT_STATE_DIR", state)
	t.Setenv("ADJUTANT_ACP_MODE", config.HarnessClaude)
	t.Setenv("ADJUTANT_CLAUDE_CREDENTIALS_FILE", filepath.Join(state, "share", ".credentials.json"))
	setupIsolation()
	if !isolation.Dropped || isolation.Err != nil || os.Geteuid() != privdrop.RunnerUID || !toolfs.Split() || !splitToolDir() {
		t.Fatalf("not dropped: %+v, uid %d, tool dir ready %v", isolation, os.Geteuid(), toolDirReady)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClaudeConfigDir != filepath.Join(state, "claude") || cfg.StateDir != filepath.Join(state, drain.StateDriveDir) {
		t.Fatalf("claude %s, state %s", cfg.ClaudeConfigDir, cfg.StateDir)
	}
	if got, err := os.ReadFile(filepath.Join(cfg.StateDir, "sharkfin-watch.state")); err != nil || string(got) != "4711\n" {
		t.Errorf("migrated state: %q %v", got, err)
	}
	if _, err := os.ReadDir(cfg.ClaudeConfigDir); !os.IsPermission(err) {
		t.Errorf("the runner itself can read the provider folder: %v", err)
	}
	if !auth.Ready(cfg.AuthSentinel) {
		t.Error("the shared sign-in is not seen")
	}
	if wrote, err := syncWorkerCredentials(cfg, auth.NewSyncTracker()); err != nil || !wrote {
		t.Fatalf("sync: %v %v", wrote, err)
	}
	if _, err := prepareAgent(cfg); err != nil {
		t.Fatal(err)
	}
	if err := ensureCopilotHooks(cfg.CopilotConfigDir, ""); err != nil {
		t.Fatal(err)
	}
	if err := ensureGrokHooks(cfg.GrokConfigDir, ""); err != nil {
		t.Fatal(err)
	}
	if err := ensureAgyHooks(cfg.GeminiDir, ""); err != nil {
		t.Fatal(err)
	}
	tool := func(script string, env ...string) (string, error) {
		out, err := spawn.Tool(t.Context(), "/bin/sh", []string{"-c", script}, spawn.Options{Dir: "/", Env: env}).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	for _, f := range []string{"claude/settings.json", "claude/.credentials.json", "copilot/hooks/" + copilotHookFile, "gemini/config/hooks.json", "grok/hooks/" + grokHookFile} {
		if got, err := tool(`stat -c "%u:%g %a" "$F" && test -s "$F" && test -r "$F"`, "F="+filepath.Join(state, f)); err != nil || got != "1000:1000 600" {
			t.Errorf("%s for the tool user: %s, %v", f, got, err)
		}
	}
	// A tool moves the backup folder away and puts a link to the runner's own state
	// in its place: the backup goes on in the folder it opened before the drop.
	if out, err := tool(`mkdir -p "$D/claude/projects/p" && echo hi > "$D/claude/projects/p/s.jsonl" &&
		mv "$D/.adjutant-backup" "$D/moved" && mkdir "$D/.adjutant-backup" && ln -s "$S" "$D/.adjutant-backup/claude"`,
		"D="+state, "S="+cfg.StateDir); err != nil {
		t.Fatalf("move the backup: %s %v", out, err)
	}
	if b := newClaudeBackup(cfg, t.Logf); b == nil {
		t.Error("no backup")
	} else if st, err := b.b.Run(t.Context()); err != nil || st.Copied != 1 || st.Failed != 0 {
		t.Errorf("backup: %+v %v", st, err)
	}
	if got, err := os.ReadFile(filepath.Join(state, "moved", "claude", "files", "projects", "p", "s.jsonl")); err != nil || string(got) != "hi\n" {
		t.Errorf("copy in the opened folder: %q %v", got, err)
	}
	for _, f := range []string{"files", "index.json"} {
		if _, err := os.Lstat(filepath.Join(cfg.StateDir, f)); !os.IsNotExist(err) {
			t.Errorf("the backup wrote %s into the runner's state: %v", f, err)
		}
	}
	if out, err := tool(`ls "$D/moved/claude"`, "D="+state); err == nil {
		t.Errorf("a tool can read the backup: %s", out)
	}
	// A tool plants a symlink to a runner file as the shared sign-in.
	secret := filepath.Join(cfg.StateDir, "runner-secret")
	if err := os.WriteFile(secret, []byte("runner only"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(secret)
	if out, err := tool(`ln -sf "$S" "$F"`, "S="+secret, "F="+cfg.ClaudeCredentialsFile); err != nil {
		t.Fatalf("plant: %s %v", out, err)
	}
	if _, err := syncWorkerCredentials(cfg, auth.NewSyncTracker()); err == nil {
		t.Error("the runner copied its own file for a tool")
	}
	if data, _ := toolfs.ReadFile(filepath.Join(cfg.ClaudeConfigDir, ".credentials.json")); bytes.Contains(data, []byte("runner only")) {
		t.Fatal("a runner file reached the tool user")
	}
	// The hand-in socket answers the tool user and is not writable otherwise.
	gate := watch.NewLatchedHandInGate(nil, func() string { return "held" }, nil, nil)
	stop, err := watch.ServeHandInGate(t.Context(), handInSocket(cfg), gate, handInPeer())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := syscall.Access(handInSocket(cfg), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := tool(`stat -c "%u:%g %a" "$F"; ! touch /run/adjutant-tools/x 2>/dev/null && ! rm -f "$F" 2>/dev/null`, "F="+handInSocket(cfg)); err != nil || got != "999:1000 660" {
		t.Errorf("hand-in socket for the tool user: %s, %v", got, err)
	}
	cmd := spawn.Tool(t.Context(), selfExe, []string{"--guard-bash"}, spawn.Options{Dir: "/", Env: append([]string{watch.HandInSocketEnv + "=" + handInSocket(cfg)}, cfg.FlowTemplate.HandInEnviron()...)})
	cmd.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"flow items transition wi_1 --transition ` + cfg.FlowTemplate.HandIn + `"}}`)
	if out, err := cmd.Output(); err != nil || !strings.Contains(string(out), "held") {
		t.Errorf("guard hook as the tool user: %s, %v", out, err)
	}
}

// TestRootStartIdentity drops as root the way main does for each mode and checks
// the result. Same conditions as TestRootStartKeepsProviderFolders.
func TestRootStartIdentity(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("ADJUTANT_ROOT_TEST") != "1" {
		t.Skip("needs root and ADJUTANT_ROOT_TEST=1 on a disposable machine")
	}
	if child := os.Getenv(rootStartChildEnv); child != "" {
		var err error
		if args := strings.Fields(child); args[0] == "models" || keeperRequested(args, os.Getenv) {
			err = becomeToolUser()
		} else {
			setupIsolation()
			err = isolation.Err
		}
		if err != nil {
			t.Fatal(err)
		}
		status, err := os.ReadFile("/proc/self/status")
		if err != nil {
			t.Fatal(err)
		}
		st, err := privdrop.ParseStatus(bytes.NewReader(status))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("IDENTITY %d:%d groups=%d eff=%x bnd=%x nnp=%d\n", st.UIDs[0], st.GIDs[0], len(st.Groups), st.CapEff, st.CapBnd, st.NoNewPrivs)
		return
	}
	const runner, tool = "IDENTITY 999:999 groups=0 eff=e0 bnd=e0 nnp=1", "IDENTITY 1000:1000 groups=0 eff=0 bnd=0 nnp=1"
	for _, c := range []struct{ args, keeperEnv, want string }{
		{"--work-item wi_1", "", runner},
		{"--check", "", runner},
		{"--check", "true", runner},
		{"--auth-keeper", "", tool},
		{"--work-item=", "on", tool}, // keeper by environment
		{"models", "", tool},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRootStartIdentity$")
		cmd.Env = append(os.Environ(), rootStartChildEnv+"="+c.args, "ADJUTANT_AUTH_KEEPER="+c.keeperEnv, "ADJUTANT_STATE_DIR="+t.TempDir())
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), c.want+"\n") {
			t.Errorf("%s (env %q): %v, want %s\n%s", c.args, c.keeperEnv, err, c.want, out)
		}
	}
	// No internal helper runs as root.
	for _, h := range []string{toolfs.HelperArg, claudebackup.HelperArg, privdrop.ReadArg, privdrop.ReaperArg, drain.RefsHelperArg} {
		cmd := exec.Command(os.Args[0], h, "x")
		cmd.Env = append(os.Environ(), runMainEnv+"=adjutant-acp")
		if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 {
			t.Errorf("%s as root: exit %d\n%s", h, cmd.ProcessState.ExitCode(), out)
		}
	}
}
