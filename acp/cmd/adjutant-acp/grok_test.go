// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/drain"
	"github.com/Work-Fort/Adjutant/acp/internal/watch"
)

// grokSignIn is an auth.json as the Grok Build CLI writes it.
func grokSignIn(access, refresh string, ttl time.Duration) string {
	entry := map[string]any{"key": access, "auth_mode": "oidc", "user_id": "u", "expires_at": time.Now().Add(ttl).UTC().Format(time.RFC3339)}
	if refresh != "" {
		entry["refresh_token"] = refresh
	}
	b, _ := json.Marshal(map[string]any{"https://auth.x.ai::client": entry})
	return string(b)
}

// grokGuardInput is the input that grok 1.0.122 gives a PreToolUse hook: the
// call is in it in two spellings.
func grokGuardInput(tool string, input any, truncated bool) string {
	b, _ := json.Marshal(map[string]any{
		"hookEventName": "pre_tool_use", "hook_event_name": "PreToolUse", "cwd": "/workspace",
		"toolName": tool, "tool_name": tool, "toolInput": input, "tool_input": input, "toolInputTruncated": truncated,
	})
	return string(b)
}

func TestRunGuardBashGrokPreToolUse(t *testing.T) {
	loop := map[string]string{"command": "until false; do sleep 10; done"}
	for _, tc := range []struct {
		name, input string
		deny        bool
	}{
		{"blocked", grokGuardInput("run_terminal_command", loop, false), true},
		{"old name", grokGuardInput("run_terminal_cmd", loop, false), true},
		{"monitor", grokGuardInput("monitor", loop, false), true},
		{"truncated", grokGuardInput("run_terminal_command", map[string]string{"command": "ls"}, true), true},
		{"no command", grokGuardInput("run_terminal_command", map[string]string{"cmd": "ls"}, false), true},
		{"allowed", grokGuardInput("run_terminal_command", map[string]string{"command": "go test ./..."}, false), false},
		{"other tool", grokGuardInput("search_replace", loop, false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if code := runGuardBash(strings.NewReader(tc.input), &out, &errBuf, noEnv); code != 0 {
				t.Fatalf("exit %d (stderr %q)", code, errBuf.String())
			}
			if !tc.deny {
				if out.Len() != 0 {
					t.Fatalf("output %q for an allowed tool", out.String())
				}
				return
			}
			var resp struct{ Decision, Reason string }
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Decision != "deny" || !strings.Contains(resp.Reason, "Adjutant bash guardrail") {
				t.Fatalf("output %q, %v", out.String(), err)
			}
		})
	}
}

func TestRunGuardBashGrokHoldsHandIn(t *testing.T) {
	path, asked := fakeHandInRunner(t, "The runner held this hand-in: Message #adjutant#7 from lead")
	env := func(k string) string {
		if k == watch.HandInSocketEnv {
			return path
		}
		return ""
	}
	var out, errBuf bytes.Buffer
	in := grokGuardInput("run_terminal_command", map[string]string{"command": "flow items transition wi_1 --transition trn_df_review"}, false)
	if code := runGuardBash(strings.NewReader(in), &out, &errBuf, env); code != 0 || !strings.Contains(out.String(), `"deny"`) || !strings.Contains(out.String(), "#adjutant#7") {
		t.Fatalf("exit %d, output %q", code, out.String())
	}
	if asked.Load() != 1 {
		t.Errorf("runner asked %d times, want 1", asked.Load())
	}
}

func TestPrepareGrokAgent(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{ACPMode: config.HarnessGrok, GrokConfigDir: filepath.Join(root, "grok")}
	hook := filepath.Join(cfg.GrokConfigDir, "hooks", grokHookFile)
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte(`{"hooks":{}}`), 0o644); err != nil { // a changed file is replaced
		t.Fatal(err)
	}
	env, err := prepareAgent(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GROK_HOME=" + cfg.GrokConfigDir, "GROK_DISABLE_AUTOUPDATER=1", "GROK_FOLDER_TRUST=1", grokNoAPIKey} {
		if !slices.Contains(env, want) {
			t.Errorf("env %q lacks %q", env, want)
		}
	}
	var parsed struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct {
				Type, Command string
				Timeout       int
			}
		}
	}
	if err := json.Unmarshal([]byte(readLog(t, hook)), &parsed); err != nil {
		t.Fatal(err)
	}
	pre := parsed.Hooks["PreToolUse"]
	if len(pre) != 1 || len(pre[0].Hooks) != 1 || !strings.HasSuffix(pre[0].Hooks[0].Command, " --guard-bash") || pre[0].Hooks[0].Timeout <= 10 {
		t.Fatalf("hooks %+v", parsed)
	}
	for _, tool := range append([]string{"Bash"}, grokShellTools...) {
		if !slices.Contains(strings.Split(pre[0].Matcher, "|"), tool) {
			t.Errorf("matcher %q lacks %s", pre[0].Matcher, tool)
		}
	}
	if secret, err := agentSecretEnv(cfg); secret != nil || err != nil {
		t.Errorf("secret env of a subscription: %d, %v", len(secret), err)
	}

	// With an explicit API key, the key is the only credential.
	cfg.XAIAPIKey = "xai-key"
	if env, _ := prepareAgent(cfg); slices.Contains(env, grokNoAPIKey) || strings.Contains(strings.Join(env, " "), "xai-key") {
		t.Errorf("env with an API key: %d entries", len(env))
	}
	if secret, _ := agentSecretEnv(cfg); !slices.Equal(secret, []string{"XAI_API_KEY=xai-key"}) {
		t.Error("the API key was not passed")
	}
	if secret, _ := agentSecretEnv(config.Config{ACPMode: "agy", XAIAPIKey: "xai-key"}); secret != nil {
		t.Error("API key for another agent")
	}
	if meta := promptDoneMeta(cfg, promptDoneAgent{Slug: "a"}, 0, "ok"); meta.GrokHome != cfg.GrokConfigDir || meta.ACPMode != "grok" {
		t.Errorf("meta %+v", meta)
	}

	// Without the hook, the CLI's only guard, no session starts.
	blocked := config.Config{ACPMode: config.HarnessGrok, GrokConfigDir: filepath.Join(root, "blocked")}
	if err := os.MkdirAll(blocked.GrokConfigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked.GrokConfigDir, "hooks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareAgent(blocked); err == nil {
		t.Error("prepared without a guard hook")
	}
}

func grokProfile(account, ref string, revision int) string {
	return fmt.Sprintf(`{"account":%q,"account_kind":"grok-acp","runtime":"adjutant-acp","harness":"grok","provider":"xai","model":"Gemini X","credential_ref":%q,"settings":{},"profile_revision":%d}`, account, ref, revision)
}

// grokAmbient is an environment full of ways to sign the CLI in differently.
func grokAmbient() map[string]string {
	env := map[string]string{"GROK_HOME": "/other/home", "GROK_FOLDER_TRUST": "0"}
	for _, name := range config.GrokAccountEnv() {
		env[name] = "SHARED-TOKEN-ambient"
	}
	return env
}

// The env config is Claude; the profile switches to the Grok Build CLI with the
// keeper's shared sign-in.
func TestGrokProfileDaemon(t *testing.T) {
	d := newProfileDaemon(t, grokProfile("grok-work", "grok-a", 2), grokAmbient())
	shared := grokSignIn("SHARED-TOKEN-a", "", time.Hour)
	d.write("auth/grok-a/auth.json", shared)
	d.script("tools/bin/grok", fakeProfileACP)
	d.start()
	d.waitReady(2)
	if got := d.file("grok.args"); got != "agent --no-leader stdio\n" {
		t.Errorf("grok args %q", got)
	}
	env := d.file("grok.env")
	for _, want := range []string{"GROK_HOME=" + filepath.Join(d.state, "grok") + "\n", "GROK_FOLDER_TRUST=1\n", "GROK_DISABLE_API_KEY_AUTH=1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("agent env lacks %q", want)
		}
	}
	if strings.Contains(env, "SHARED-TOKEN") {
		t.Error("a credential is in the agent's environment")
	}
	d.requireNoEnv("grok", config.GrokAccountEnv()...)
	if got := d.file("state/grok/auth.json"); got != shared {
		t.Error("the shared sign-in was not copied")
	}
	for path, want := range map[string]os.FileMode{"grok": 0o700, "grok/auth.json": 0o600} {
		if info, err := os.Stat(filepath.Join(d.state, path)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", path, info, err)
		}
	}
	if got := d.file("grok.models"); got != "gemini-x\n" {
		t.Errorf("models %q", got)
	}
	if d.file("fake-acp.args") != "" {
		t.Error("the env-configured agent was started")
	}
}

// TestGrokProfileIsolation: what one Grok account's sign-in can reach, for a
// persistent agent with a Hive profile (embedded or connected, the runner sees
// the same) and for a worker with a dispatch profile.
func TestGrokProfileIsolation(t *testing.T) {
	t.Run("agent", func(t *testing.T) {
		d := newProfileDaemon(t, grokProfile("grok-a", "grok-a", 1), grokAmbient())
		d.write("auth/grok-a/auth.json", grokSignIn("SHARED-TOKEN-a1", "", time.Hour))
		d.write("auth/grok-b/auth.json", grokSignIn("SHARED-TOKEN-b", "", time.Hour))
		d.script("tools/bin/grok", fakeProfileACP)
		d.start()
		d.waitReady(1)
		d.turn("one")
		signIn := func() string { return d.file("state/grok/auth.json") }

		// The keeper renewed the sign-in: the next turn has it.
		d.write("auth/grok-a/auth.json", grokSignIn("SHARED-TOKEN-a2", "", 2*time.Hour))
		d.turn("two")
		if !strings.Contains(signIn(), "SHARED-TOKEN-a2") {
			t.Error("the renewed sign-in was not copied")
		}
		// The agent never writes to the share.
		d.write("state/grok/auth.json", grokSignIn("SHARED-TOKEN-own", "", time.Hour))
		d.turn("three")
		if got := d.file("auth/grok-a/auth.json"); !strings.Contains(got, "SHARED-TOKEN-a2") {
			t.Error("the shared sign-in changed")
		}
		// Another account replaces the sign-in.
		d.hive.set(grokProfile("grok-b", "grok-b", 2))
		d.turn("four")
		d.waitReady(2)
		if got := signIn(); !strings.Contains(got, "SHARED-TOKEN-b") {
			t.Error("the agent does not have the new account's sign-in")
		}
		// An account without a sign-in on the share (revoked) is refused, and
		// gets neither the other account's nor the API key of the environment.
		d.hive.set(grokProfile("grok-c", "grok-c", 3))
		d.turn("five")
		if s := d.status(); s.Revision != 2 {
			t.Errorf("status %+v, want to stay on revision 2", s)
		}
		// Without a ref, a copy of a shared sign-in is not its own login.
		d.hive.set(grokProfile("grok-own", "", 4))
		d.turn("six")
		if s := d.status(); s.Revision != 2 {
			t.Errorf("status %+v, want to stay on revision 2", s)
		}
		if strings.Contains(d.file("grok.env"), "SHARED-TOKEN") {
			t.Error("a credential is in the agent's environment")
		}
		// Another harness: the copy goes, the share stays.
		d.hive.set(claudeProfile("opus-y", "claude", 5))
		d.turn("seven")
		d.waitReady(5)
		if signIn() != "" || d.file("state/grok/"+grokMarker) != "" || d.file("auth/grok-b/auth.json") == "" {
			t.Error("wrong sign-ins after the switch to Claude")
		}
	})

	worker := func(t *testing.T, mode, ref string) workerHarness {
		c := signInCase{"grok profile", "grok", true, true}
		env, file := c.env(t)
		for k, v := range grokAmbient() {
			env[k] = v
		}
		if err := os.WriteFile(file, []byte(grokSignIn("SHARED-TOKEN-w", "", time.Hour)), 0o600); err != nil {
			t.Fatal(err)
		}
		if ref != "ref" {
			if err := os.Rename(filepath.Dir(file), filepath.Join(filepath.Dir(filepath.Dir(file)), "another")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return newWorkerHarness(t, mode, env)
	}
	t.Run("worker", func(t *testing.T) {
		code, prompts, logs := runWorkerE2E(t, worker(t, "ok", "ref"))
		if code != 0 || len(prompts) != 1 || !strings.Contains(logs, handedInLog) {
			t.Errorf("exit code %d with %d prompts; log:\n%s", code, len(prompts), logs)
		}
		if strings.Contains(logs, "SHARED-TOKEN") {
			t.Error("a credential was logged")
		}
	})
	t.Run("worker with another account's sign-in only", func(t *testing.T) {
		setSignInWait(t, 100*time.Millisecond)
		requireWorker(t, worker(t, "ok", "other"), 77, 0, "", noSignInLog)
	})
}

// Without a credential_ref, the CLI needs its own sign-in.
func TestGrokProfileWithoutRefNeedsOwnSignIn(t *testing.T) {
	d := newProfileDaemon(t, grokProfile("grok-own", "", 3), map[string]string{"XAI_API_KEY": "SHARED-TOKEN-ambient"})
	d.script("tools/bin/grok", fakeProfileACP)
	d.start()
	d.waitError("no login of its own")
	d.write("state/grok/auth.json", grokSignIn("SHARED-TOKEN-own", "rt", time.Hour))
	d.waitReady(3)
	d.requireNoEnv("grok", "XAI_API_KEY")
}

func TestFailureReasonGrok(t *testing.T) {
	for raw, want := range map[string]drain.Reason{
		// As grok 1.0.122 sent them.
		`{"code":-32000,"message":"Authentication required","data":"no auth method id provided"}`:                                                                         drain.ReasonSignIn,
		`{"code":-32603,"message":"Internal error","data":{"message":"Unauthorized (401) from https://example.invalid/v1/responses: x\n\n  Model: y","http_status":401}}`: drain.ReasonSignIn,
		`{"code":-32003,"message":"Rate limited","data":"API error (status 429 Too Many Requests): x"}`:                                                                   drain.ReasonProviderLimit,
		`{"code":-32603,"message":"Internal error","data":{"message":"API error (status 402 Payment Required): x","http_status":402}}`:                                    drain.ReasonProviderLimit,
		// From its source.
		"{\"code\":-32603,\"message\":\"Internal error\",\"data\":\"Session expired. Run `grok login` to re-authenticate.\"}": drain.ReasonSignIn,
		`{"code":-32603,"message":"Internal error","data":"You are not authenticated."}`:                                      drain.ReasonSignIn,
		`{"code":-32603,"message":"Internal error","data":"subscription:free-usage-exhausted"}`:                               drain.ReasonProviderLimit,
		`{"code":-32603,"message":"Model is temporarily overloaded"}`:                                                         drain.ReasonProviderLimit,
		`{"code":-32603,"message":"Internal error","data":"something else"}`:                                                  "",
	} {
		dir := t.TempDir()
		bin := filepath.Join(dir, "grok")
		// The error goes through the real client, which reads its data.
		script := "#!/usr/bin/env bash\nread -r line\nid=$(printf '%s' \"$line\" | sed -n 's/.*\"id\":\\([0-9]*\\).*/\\1/p')\n" +
			"printf '{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":%s}\\n' \"$id\" " + shellQuote(raw) + "\ncat >/dev/null\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		c, err := acpclient.StartForCheck(bin, nil, dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err = c.Initialize(ctx, nil)
		cancel()
		c.CloseGroup(time.Second)
		if got := failureReason(err, ""); got != want {
			t.Errorf("failureReason(%v) = %q, want %q", err, got, want)
		}
	}
}

// A refused sign-in ends a worker with worker.ExitSignIn.
func TestWorkerGrokSignInRefused(t *testing.T) {
	setSignInWait(t, 100*time.Millisecond)
	env, file := (signInCase{"grok profile", "grok", true, true}).env(t)
	putSignIn(t, file)
	env["ADJUTANT_WORKER_AUTH_RETRY_WAIT"] = "100ms"
	env["FAKE_ACP_ERROR"] = "{\"code\":-32603,\"message\":\"Internal error\",\"data\":\"Session expired. Run `grok login` to re-authenticate.\"}"
	h := newWorkerHarness(t, "error", env)
	requireWorker(t, h, 77, 1, "error", refusedLog)
}

// --check tests the real arguments and environment.
func TestCheckGrok(t *testing.T) {
	root := t.TempDir()
	wrapper, argsLog := filepath.Join(root, "grok"), filepath.Join(root, "args")
	if err := os.WriteFile(wrapper, []byte("#!/usr/bin/env bash\nprintf '%s|' \"$@\" > "+shellQuote(argsLog)+"\nprintf '%s' \"$XAI_API_KEY\" > "+shellQuote(argsLog)+".key\nexec \"$FAKE_ACP\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := newCheckHarness(t, map[string]string{"ADJUTANT_ACP_MODE": "grok", "XAI_API_KEY": "xai-check", "ADJUTANT_GROK_CONFIG_DIR": filepath.Join(root, "home")})
	t.Setenv("FAKE_ACP", os.Getenv("ADJUTANT_ACP_BIN"))
	t.Setenv("ADJUTANT_ACP_BIN", wrapper)
	if report := h.require(t, 0, "ok"); report["harness"] != "grok" || report["provider"] != "xai" {
		t.Errorf("report %v", report)
	}
	if got := readLog(t, argsLog); got != "agent|--no-leader|stdio|" {
		t.Errorf("args %q", got)
	}
	if readLog(t, argsLog+".key") != "xai-check" {
		t.Error("the explicit key was not passed")
	}
}

// The keeper reports the models of a Grok session signed in with the published
// sign-in, in a home of its own.
func TestGrokModelsReported(t *testing.T) {
	cfg, logFile := copilotEnv(t)
	bin := filepath.Join(cfg.ToolsDir, "bin", "grok")
	fake := strings.Replace(fakeCopilotACP, "#!/usr/bin/env bash\n", "#!/usr/bin/env bash\ncp \"$GROK_HOME/auth.json\" \"$FAKE_LOG.auth\"; echo \"$*|$GROK_DISABLE_API_KEY_AUTH|$XAI_API_KEY\" > \"$FAKE_LOG.grok\"\n", 1)
	if err := os.WriteFile(bin, []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XAI_API_KEY", "xai-other")
	cfg, err := config.LoadFromLookup(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	h := newFakeCatalog()
	h.kinds["grok"] = "grok-acp"
	r, err := newModelReporter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.hive, r.keeper = h, true
	path := filepath.Join(t.TempDir(), "auth.json")
	r.grokAuth = func(string) string { return path }
	for name, content := range map[string]string{"missing": "", "api key": `{"xai::api_key":{"key":"xai-k","auth_mode":"api_key"}}`} {
		if content != "" {
			writeDummy(t, path, content)
		}
		if err := r.round(context.Background(), "grok", true, false, io.Discard); err == nil || len(h.puts) != 0 || strings.Contains(err.Error(), "xai-k") {
			t.Errorf("%s: %v, %d puts", name, err, len(h.puts))
		}
	}
	writeDummy(t, path, grokSignIn("at-models", "rt-models", time.Hour))
	if err := r.round(context.Background(), "grok", true, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(h.puts) != 1 || len(h.puts[0].Models) != 2 || !h.puts[0].Complete {
		t.Fatalf("puts %+v", h.puts)
	}
	if got := readLog(t, logFile+".grok"); got != "agent --no-leader stdio|1|\n" {
		t.Errorf("started with %q", got)
	}
	if got := readLog(t, logFile+".auth"); !strings.Contains(got, "at-models") || strings.Contains(got, "rt-models") {
		t.Error("wrong sign-in in the CLI's home")
	}
	r.grokAuth = nil
	if err := r.round(context.Background(), "grok", true, false, io.Discard); err == nil || !strings.Contains(err.Error(), "sign-in keeper") {
		t.Errorf("outside the keeper: %v", err)
	}
}
