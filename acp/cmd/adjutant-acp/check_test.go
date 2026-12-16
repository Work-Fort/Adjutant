// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	checkKey  = "sk-ant-api-SECRET"
	checkLeak = "PROVIDER-OUTPUT"
)

// fakeCheckACP answers like an ACP agent: the prompt with $FAKE_ANSWER as text
// and $FAKE_STOP, or with the error $FAKE_PROMPT_ERROR. $FAKE_SESSION_ERROR and
// $FAKE_MODEL_ERROR are for session/new and the model setting. With
// $FAKE_RENEW, the first prompt is refused after the shared sign-in was
// replaced. $FAKE_HANG is the method that gets no answer, and $FAKE_SIGNAL=1
// then stops the runner. $FAKE_CHILD starts a child that ignores SIGTERM.
const fakeCheckACP = `#!/usr/bin/env bash
echo "$checkKey ` + checkLeak + `" >&2
echo $$ >> "$FAKE_LOG.pids"
if [ -n "$FAKE_CHILD" ]; then
  ( trap '' TERM; exec sleep 300 ) < /dev/null > /dev/null 2>&1 &
  echo $! >> "$FAKE_LOG.pids"
fi
fail() { printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$1"; }
reply() { printf '{"jsonrpc":"2.0","id":%s,"result":%s}\n' "$id" "$1"; }
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$FAKE_LOG"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  if [ -n "$method" ] && [ "$method" = "$FAKE_HANG" ]; then
    if [ "$FAKE_SIGNAL" = 1 ]; then kill -TERM "$PPID"; fi
    continue
  fi
  case "$method" in
    initialize) reply '{"protocolVersion":1}' ;;
    session/new)
      if [ -n "$FAKE_SESSION_ERROR" ]; then fail "$FAKE_SESSION_ERROR"; continue; fi
      reply '{"sessionId":"s","configOptions":[{"id":"model","category":"model","currentValue":"agent-model","options":[]}]}' ;;
    session/set_config_option)
      if [ -n "$FAKE_MODEL_ERROR" ]; then fail "$FAKE_MODEL_ERROR"; continue; fi
      reply '{}' ;;
    session/prompt)
      if [ -n "$FAKE_RENEW" ] && ! grep -q renewed "$FAKE_RENEW"; then
        echo renewed > "$FAKE_RENEW"; fail '{"code":-32000,"message":"expired"}'; continue
      fi
      if [ -n "$FAKE_PROMPT_ERROR" ]; then fail "$FAKE_PROMPT_ERROR"; continue; fi
      printf '{"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"options":[{"optionId":"yes","kind":"allow_once"}]}}\n'
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$FAKE_ANSWER"
      IFS= read -r line; printf '%s\n' "$line" >> "$FAKE_LOG"
      reply '{"stopReason":"'"$FAKE_STOP"'"}' ;;
  esac
done
`

type checkHarness struct {
	workerHarness
	log string // what the agent received
}

func newCheckHarness(t *testing.T, env map[string]string) checkHarness {
	t.Helper()
	root := t.TempDir()
	acp := filepath.Join(root, "fake-acp")
	if err := os.WriteFile(acp, []byte(fakeCheckACP), 0o755); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{
		"ADJUTANT_ACP_BIN":   acp,
		"ANTHROPIC_API_KEY":  checkKey,
		"ANTHROPIC_MODEL":    "",
		"AGY_CLI_MODEL":      "",
		"FAKE_LOG":           filepath.Join(root, "acp.log"),
		"FAKE_ANSWER":        "OK " + checkLeak,
		"FAKE_STOP":          "end_turn",
		"FAKE_PROMPT_ERROR":  "",
		"FAKE_SESSION_ERROR": "",
		"FAKE_MODEL_ERROR":   "",
		"FAKE_RENEW":         "",
		"FAKE_HANG":          "",
		"FAKE_SIGNAL":        "",
		"FAKE_CHILD":         "",
		"checkKey":           checkKey,
		// Ignored by a check:
		"FLOW_WORK_ITEM_ID":    "wi_e2e",
		"HIVE_TOKEN_FILE":      "/nonexistent/token",
		"ADJUTANT_GIT_REPO":    "/nonexistent/repo",
		"ADJUTANT_AUTH_KEEPER": "true",
	}
	for k, v := range env {
		all[k] = v
	}
	return checkHarness{newWorkerHarness(t, "", all), all["FAKE_LOG"]}
}

// run runs --check and returns the exit code, the report and the log. It fails
// if anything secret or more than the report is printed, if a process is left,
// or if Flow, Sharkfin or the hook was called.
func (h checkHarness) run(t *testing.T, args ...string) (int, map[string]string, string) {
	t.Helper()
	outFile, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()
	var logs bytes.Buffer
	stdout, stderr := os.Stdout, os.Stderr
	errFile, err := os.Create(outFile.Name() + ".err")
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()
	log.SetOutput(&logs)
	os.Stdout, os.Stderr = outFile, errFile
	code := runWithArgs(t, append([]string{"--check"}, args...)...)
	os.Stdout, os.Stderr = stdout, stderr
	log.SetOutput(os.Stderr)

	out, printed := readLog(t, outFile.Name()), logs.String()+readLog(t, errFile.Name())
	var report map[string]string
	if err := json.Unmarshal([]byte(out), &report); err != nil || strings.Count(out, "\n") != 1 || len(report) != 4 {
		t.Fatalf("stdout %q is not one report (%v); log:\n%s", out, err, printed)
	}
	for _, secret := range []string{checkKey, checkLeak, "renewed"} {
		if strings.Contains(out+printed, secret) {
			t.Errorf("%q was printed; stdout %s, log:\n%s", secret, out, printed)
		}
	}
	for _, pid := range strings.Fields(readLog(t, h.log+".pids")) {
		if n, _ := strconv.Atoi(pid); processRuns(n) {
			t.Errorf("process %d of the agent is left", n)
		}
	}
	if calls := readLog(t, h.flowLog) + readLog(t, h.sharkfinLog) + readLog(t, h.hookLog); calls != "" {
		t.Errorf("unexpected calls: %s", calls)
	}
	return code, report, printed
}

// processRuns reports whether pid exists and is not just waiting to be reaped.
// A killed process needs a moment to end.
func processRuns(pid int) bool {
	for range 100 {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil || bytes.Contains(stat, []byte(") Z ")) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

func (h checkHarness) require(t *testing.T, code int, result string, args ...string) map[string]string {
	t.Helper()
	got, report, logs := h.run(t, args...)
	if got != code || report["result"] != result {
		t.Fatalf("exit code %d, report %v; want %d, %s; log:\n%s", got, report, code, result, logs)
	}
	return report
}

func TestCheckResults(t *testing.T) {
	internal := func(message, kind string) string {
		return `{"code":-32603,"message":"Internal error","data":{"details":"` + message + ` ` + checkLeak + `","errorKind":"` + kind + `"}}`
	}
	for _, tc := range []struct {
		name   string
		env    map[string]string
		code   int
		result string
	}{
		{"ok", nil, 0, "ok"},
		{"token limit", map[string]string{"FAKE_STOP": "max_tokens", "FAKE_ANSWER": ""}, 0, "ok"},
		{"no answer", map[string]string{"FAKE_ANSWER": ""}, 1, "failed"},
		{"refusal", map[string]string{"FAKE_STOP": "refusal"}, 1, "failed"},
		{"other error", map[string]string{"FAKE_PROMPT_ERROR": internal("API Error: 500", "server_error")}, 1, "failed"},
		{"not ACP", map[string]string{"ADJUTANT_ACP_BIN": "/bin/true"}, 1, "failed"},

		{"session refused", map[string]string{"FAKE_SESSION_ERROR": `{"code":-32000,"message":"` + checkLeak + `"}`}, 77, "sign_in_rejected"},
		{"sign-in refused", map[string]string{"FAKE_PROMPT_ERROR": internal("", "authentication_failed")}, 77, "sign_in_rejected"},
		{"no sign-in", map[string]string{"ANTHROPIC_API_KEY": ""}, 77, "sign_in_rejected"},
		{"missing key file", map[string]string{"ANTHROPIC_API_KEY_FILE": "/nonexistent/key"}, 77, "sign_in_rejected"},
		{"missing shared sign-in", map[string]string{"ANTHROPIC_API_KEY": "", "ADJUTANT_CLAUDE_CREDENTIALS_FILE": "/nonexistent/c"}, 77, "sign_in_rejected"},
		{"agy key refused", map[string]string{"FAKE_ANSWER": `\n⚠ API key not valid ` + checkLeak}, 77, "sign_in_rejected"},

		{"unknown model", map[string]string{"FAKE_PROMPT_ERROR": internal("", "model_not_found")}, 78, "model_not_found"},
		{"agy unknown model", map[string]string{"FAKE_ANSWER": `\n⚠ models/x is not found for API version v1 ` + checkLeak}, 78, "model_not_found"},

		{"connection refused", map[string]string{"FAKE_PROMPT_ERROR": internal("API Error: Connection refused (ECONNREFUSED)", "server_error")}, 79, "unreachable"},
		{"unknown host", map[string]string{"FAKE_PROMPT_ERROR": internal("API Error: Can't reach the API server (ENOTFOUND)", "server_error")}, 79, "unreachable"},
		{"certificate", map[string]string{"FAKE_PROMPT_ERROR": internal("Self-signed certificate detected", "server_error")}, 79, "unreachable"},
		{"agy no connection", map[string]string{"FAKE_ANSWER": `\n⚠ There was a network issue connecting to the server`}, 79, "unreachable"},

		{"rate limit", map[string]string{"FAKE_PROMPT_ERROR": internal("", "rate_limit")}, 80, "limit_reached"},
		{"quota", map[string]string{"FAKE_PROMPT_ERROR": `{"code":-32003,"message":"` + checkLeak + `"}`}, 80, "limit_reached"},
		{"overload", map[string]string{"FAKE_PROMPT_ERROR": internal("API Error: 529 Overloaded.", "server_error")}, 80, "limit_reached"},
		{"agy quota", map[string]string{"FAKE_ANSWER": `\n⚠ quota exceeded`}, 80, "limit_reached"},

		{"no agent", map[string]string{"ADJUTANT_ACP_BIN": "/nonexistent/acp"}, 81, "tool_missing"},
		{"agent not executable", map[string]string{"ADJUTANT_ACP_BIN": "/etc/passwd"}, 81, "tool_missing"},
		{"no Claude Code", map[string]string{"CLAUDE_CODE_EXECUTABLE": "/nonexistent/claude"}, 81, "tool_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCheckHarness(t, tc.env)
			report := h.require(t, tc.code, tc.result)
			if report["provider"] != "anthropic" || report["harness"] != "claude-agent-acp" {
				t.Errorf("report %v", report)
			}
			if tc.name != "ok" {
				return
			}
			if report["model"] != "agent-model" {
				t.Errorf("model %q, want the one the agent reports", report["model"])
			}
			got := readLog(t, h.log)
			for _, want := range []string{`"persistSession":false`, `"result":{"outcome":{"outcome":"cancelled"}}`, "asyncTasks"} {
				if !strings.Contains(got, want) {
					t.Errorf("the agent did not receive %s:\n%s", want, got)
				}
			}
			if n := strings.Count(got, `"session/prompt"`); n != 1 {
				t.Errorf("%d prompts, want 1", n)
			}
		})
	}
}

// An interpreter that is missing is reported by /usr/bin/env.
func TestCheckMissingInterpreter(t *testing.T) {
	for name, script := range map[string]string{
		"env":    "#!/usr/bin/env adjutant-no-such-interpreter\n",
		"direct": "#!/nonexistent/interpreter\n",
	} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agent")
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			newCheckHarness(t, map[string]string{"ADJUTANT_ACP_BIN": bin}).require(t, 81, "tool_missing")
		})
	}
}

func TestCheckTimeoutAndSignal(t *testing.T) {
	for _, method := range []string{"initialize", "session/new", "session/prompt"} {
		t.Run(method, func(t *testing.T) {
			started := time.Now()
			newCheckHarness(t, map[string]string{"FAKE_HANG": method, "FAKE_CHILD": "1"}).require(t, 82, "timeout", "--check-timeout", "2s")
			if d := time.Since(started); d > 4*time.Second {
				t.Errorf("took %s", d)
			}
			started = time.Now()
			newCheckHarness(t, map[string]string{"FAKE_HANG": method, "FAKE_SIGNAL": "1", "FAKE_CHILD": "1"}).require(t, 1, "failed", "--check-timeout", "8s")
			if d := time.Since(started); d > 5*time.Second {
				t.Errorf("ended after %s", d)
			}
		})
	}
}

func TestCheckUsage(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"now"}, {"--check-timeout", "0"}, {"--check-timeout", "soon"}} {
		newCheckHarness(t, nil).require(t, 2, "failed", args...)
	}
	newCheckHarness(t, map[string]string{"ANTHROPIC_API_KEY": "sk-ant-oat01-x"}).require(t, 2, "failed")
}

// A check next to a running worker changes the sign-in no more than a worker.
func TestCheckKeepsSignIn(t *testing.T) {
	for _, tc := range signInCases {
		t.Run(tc.name, func(t *testing.T) {
			env, file := tc.env(t)
			// HIVE_TOKEN_FILE is not ignored with HIVE_URL.
			env["HIVE_TOKEN_FILE"] = ""
			h := newCheckHarness(t, env)
			started := time.Now()
			h.require(t, 77, "sign_in_rejected")
			if d := time.Since(started); d > 3*time.Second {
				t.Errorf("waited %s for the sign-in", d)
			}
			putSignIn(t, file)
			before, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			report := h.require(t, 0, "ok")
			if report["harness"] != tc.mode {
				t.Errorf("report %v", report)
			}
			after, err := os.Stat(file)
			if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
				t.Errorf("the sign-in file was changed (%v)", err)
			}
		})
	}
}

// The shared sign-in can be renewed while the check runs.
func TestCheckRetriesWithRenewedSignIn(t *testing.T) {
	env := sharedSignIn(t, nil)
	env["FAKE_RENEW"] = env["ADJUTANT_CLAUDE_CREDENTIALS_FILE"]
	newCheckHarness(t, env).require(t, 0, "ok")
}

func TestCheckUsesHiveProfile(t *testing.T) {
	for _, tc := range []struct {
		name, ref string
		env       map[string]string
		code      int
		result    string
	}{
		{"ok", "claude", nil, 0, "ok"},
		{"refused model", "claude", map[string]string{"FAKE_MODEL_ERROR": `{"code":-32602,"message":"` + checkLeak + `"}`}, 78, "model_not_found"},
		{"model not checked", "claude", map[string]string{"FAKE_MODEL_ERROR": `{"code":-32603,"message":"` + checkLeak + `"}`}, 1, "failed"},
		{"no agent", "claude", map[string]string{"ADJUTANT_ACP_BIN": "/nonexistent/acp"}, 81, "tool_missing"},
		{"folder not mounted", "gone", nil, 2, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newProfileDaemon(t, claudeProfile("the-model", tc.ref, 3), nil)
			share, hive := os.Getenv("ADJUTANT_AUTH_SHARE_DIR"), os.Getenv("HIVE_URL")
			env := map[string]string{"HIVE_URL": hive, "ADJUTANT_AUTH_SHARE_DIR": share, "HIVE_TOKEN_FILE": ""}
			for k, v := range tc.env {
				env[k] = v
			}
			report := newCheckHarness(t, env).require(t, tc.code, tc.result)
			if report["model"] != "the-model" || report["harness"] != "claude-agent-acp" {
				t.Errorf("report %v", report)
			}
		})
	}
	t.Run("no Hive", func(t *testing.T) {
		newCheckHarness(t, map[string]string{"HIVE_URL": "http://127.0.0.1:1", "HIVE_TOKEN_FILE": "", "ADJUTANT_HIVE_RETRY_INTERVAL": "10ms"}).require(t, 1, "failed")
	})
}
