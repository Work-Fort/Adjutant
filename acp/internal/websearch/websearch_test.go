// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testKey = "BSAtestkey0123456789"

// fakeBx writes a bx that records its arguments and environment and then
// runs script.
func fakeBx(t *testing.T, script string) (bin, argsFile, envFile string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "bx")
	argsFile, envFile = filepath.Join(dir, "args"), filepath.Join(dir, "env")
	body := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done > " + argsFile + "\nenv > " + envFile + "\n" + script + "\n"
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, argsFile, envFile
}

// testEnv has HOME in a temp folder with a key file, unless key is "".
func testEnv(t *testing.T, bin, key string) (Env, string) {
	t.Helper()
	home := t.TempDir()
	old := braveAccountPath
	braveAccountPath = filepath.Join(t.TempDir(), "brave-search", "config.json")
	t.Cleanup(func() { braveAccountPath = old })
	vars := map[string]string{"HOME": home}
	cfg := BraveConfigPath(func(k string) string { return vars[k] })
	if key != "" {
		if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg, []byte(key), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	return Env{
		Getenv: func(k string) string { return vars[k] },
		LookPath: func(name string) (string, error) {
			if bin == "" || name != BraveTool {
				return "", exec.ErrNotFound
			}
			return bin, nil
		},
		Command: func(ctx context.Context, name string, args ...string) *exec.Cmd {
			if name != BraveTool {
				t.Fatalf("ran %s", name)
			}
			return exec.CommandContext(ctx, bin, args...)
		},
	}, cfg
}

func run(env Env, args ...string) (code int, resp Response, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = RunCLI(args, env, &out, &errOut)
	_ = json.Unmarshal(out.Bytes(), &resp)
	return code, resp, out.String(), errOut.String()
}

const braveAnswer = `{"type":"search","web":{"results":[
 {"title":"The <strong>Go</strong> Programming Language","url":"https://go.dev/","description":"Go is &amp; <strong>fast</strong>"},
 {"title":"no url","url":""},
 {"title":"A Tour of Go","url":"https://go.dev/tour/","description":"Learn"},
 {"title":"Third","url":"https://example.com/3"}]}}`

func TestBraveSearch(t *testing.T) {
	bin, argsFile, envFile := fakeBx(t, "cat <<'EOF'\n"+braveAnswer+"\nEOF")
	env, cfg := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
	t.Setenv("BRAVE_SEARCH_API_KEY", "from-env")
	t.Setenv("BRAVE_SEARCH_BASE_URL", "https://elsewhere.invalid")

	code, resp, stdout, stderr := run(env, "--count", "2", "--freshness", "pw", "--site", "go.dev", "--site", "golang.org", "--", "-go", "language")
	if code != ExitOK || stderr != "websearch: usage provider=brave tool=web-search.brave tool_account_id=none scope=invocation outcome=ok results=2\n" {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	want := Response{Query: "-go language", Provider: "brave", Results: []Result{
		{Rank: 1, Title: "The Go Programming Language", URL: "https://go.dev/", Snippet: "Go is & fast", Provider: "brave"},
		{Rank: 2, Title: "A Tour of Go", URL: "https://go.dev/tour/", Snippet: "Learn", Provider: "brave"},
	}}
	if got, _ := json.Marshal(resp); string(got) != mustJSON(t, want) {
		t.Errorf("got %s\nwant %s", got, mustJSON(t, want))
	}
	if strings.Count(stdout, "\n") != 1 {
		t.Errorf("want one JSON line, got %q", stdout)
	}

	args, _ := os.ReadFile(argsFile)
	wantArgs := []string{"web", "--config", cfg, "--timeout", "30", "--count", "2", "--result-filter", "web",
		"--text-decorations=false", "--freshness", "pw", "--include-site", "go.dev", "--include-site", "golang.org", "--", "-go language"}
	if got := strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"); !slices.Equal(got, wantArgs) {
		t.Errorf("bx args %q\nwant %q", got, wantArgs)
	}
	if e, _ := os.ReadFile(envFile); strings.Contains(string(e), "BRAVE_SEARCH_") {
		t.Errorf("bx got Brave variables:\n%s", e)
	}
}

func TestEmptyAnswer(t *testing.T) {
	bin, _, _ := fakeBx(t, `echo '{"type":"search"}'`)
	env, _ := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
	code, _, stdout, _ := run(env, "nothing")
	if code != ExitOK || strings.TrimSpace(stdout) != `{"query":"nothing","provider":"brave","results":[]}` {
		t.Errorf("code %d, stdout %s", code, stdout)
	}
}

// bx's own output names `bx config show-key` and may echo the key; none of it
// may reach the agent.
func TestBraveFailures(t *testing.T) {
	leak := `echo "error: key ` + testKey + ` hint: bx config show-key" >&2; echo '{"error":"` + testKey + `"}'`
	for _, tc := range []struct {
		script string
		code   int
		error  string
	}{
		{leak + "; exit 1", ExitFailed, CodeProviderError},
		{leak + "; exit 2", ExitFailed, CodeProviderError},
		{leak + "; exit 3", ExitKey, CodeKeyRejected},
		{leak + "; exit 4", ExitLimit, CodeRateLimited},
		{leak + "; exit 5", ExitUnreachable, CodeUnreachable},
		{"echo 'error: timeout: global' >&2; exit 5", ExitTimeout, CodeTimeout},
		{leak + "; exit 9", ExitFailed, CodeProviderError},
		{"echo 'not json " + testKey + "'", ExitFailed, CodeBadResponse},
	} {
		bin, _, _ := fakeBx(t, tc.script)
		env, _ := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
		code, resp, stdout, stderr := run(env, "q")
		if code != tc.code || resp.Error == nil || resp.Error.Code != tc.error || resp.Results == nil {
			t.Errorf("%s: code %d, stdout %s", tc.script, code, stdout)
		}
		if strings.Contains(stdout+stderr, testKey) || strings.Contains(stdout+stderr, "show-key") {
			t.Errorf("%s: bx output reached the agent:\n%s%s", tc.script, stdout, stderr)
		}
	}
}

func TestTimeout(t *testing.T) {
	bin, _, _ := fakeBx(t, "exec sleep 10")
	env, _ := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
	code, resp, _, _ := run(env, "--timeout", "200ms", "q")
	if code != ExitTimeout || resp.Error == nil || resp.Error.Code != CodeTimeout {
		t.Errorf("code %d, %+v", code, resp.Error)
	}
}

// Without a usable key file bx is never started, so it never prompts.
func TestKeyFileChecked(t *testing.T) {
	for _, key := range []string{"", `{"api_key":""}`, `{"api_key":42}`, `{}`, "api_key=" + testKey, `{"api_key":"` + testKey + `"`} {
		bin, argsFile, _ := fakeBx(t, "echo '{}'")
		env, _ := testEnv(t, bin, key)
		code, resp, stdout, stderr := run(env, "q")
		if code != ExitKey || resp.Error == nil || resp.Error.Code != CodeNoKey {
			t.Errorf("%q: code %d, stdout %s", key, code, stdout)
		}
		if _, err := os.Stat(argsFile); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%q: bx was started", key)
		}
		if strings.Contains(stdout+stderr, testKey) {
			t.Errorf("%q: the key was printed", key)
		}
	}
	// A folder where the file belongs.
	env, cfg := testEnv(t, "/bin/true", "")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, _, _, _ := run(env, "q"); code != ExitKey {
		t.Errorf("folder: code %d", code)
	}
}

// Without bx's own file, the mounted tool account is used.
func TestAccountMount(t *testing.T) {
	bin, argsFile, _ := fakeBx(t, "echo '{}'")
	env, _ := testEnv(t, bin, "")
	if code, resp, _, _ := run(env, "q"); code != ExitKey || !strings.Contains(resp.Error.Message, braveAccountPath) {
		t.Fatalf("code %d, %+v", code, resp.Error)
	}
	// The message also names today's place for the key and the Hive route.
	_, resp, _, _ := run(env, "q")
	for _, want := range []string{"$ADJUTANT_AUTH_SHARE_DIR/brave-search/api-key", "/run/workfort-auth/brave-search/api-key", "Hive tool binding (web-search.brave)"} {
		if !strings.Contains(resp.Error.Message, want) {
			t.Errorf("key_missing message %q does not name %q", resp.Error.Message, want)
		}
	}
	if !strings.Contains(usage, "$ADJUTANT_AUTH_SHARE_DIR/brave-search/api-key") {
		t.Error("websearch --help does not name the api-key path")
	}
	if err := os.MkdirAll(filepath.Dir(braveAccountPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(braveAccountPath, []byte(`{"api_key":"`+testKey+`"}`), 0o400); err != nil {
		t.Fatal(err)
	}
	if code, _, stdout, _ := run(env, "q"); code != ExitOK {
		t.Fatalf("code %d, %s", code, stdout)
	}
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "--config\n"+braveAccountPath+"\n") {
		t.Errorf("bx args:\n%s", args)
	}
}

func TestToolMissing(t *testing.T) {
	env, _ := testEnv(t, "", `{"api_key":"`+testKey+`"}`)
	if code, resp, _, _ := run(env, "q"); code != ExitToolMissing || resp.Error.Code != CodeToolMissing {
		t.Errorf("code %d, %+v", code, resp.Error)
	}
}

func TestConfigPath(t *testing.T) {
	for _, tc := range []struct{ xdg, home, want string }{
		{"", "/home/a", "/home/a/.config/brave-search/config.json"},
		{"/x/cfg", "/home/a", "/x/cfg/brave-search/config.json"},
		{"relative", "/home/a", "/home/a/.config/brave-search/config.json"},
		{"", "", "/home/agent/.config/brave-search/config.json"},
	} {
		vars := map[string]string{"XDG_CONFIG_HOME": tc.xdg, "HOME": tc.home}
		if got := BraveConfigPath(func(k string) string { return vars[k] }); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

func TestProviders(t *testing.T) {
	env, _ := testEnv(t, "/bin/true", "")
	code, _, stdout, _ := run(env, "--providers")
	want := `{"providers":[{"name":"brave","default":true,"ready":false,"error":{"code":"key_missing",`
	if code != ExitOK || !strings.HasPrefix(stdout, want) {
		t.Errorf("code %d, stdout %s", code, stdout)
	}
	env, _ = testEnv(t, "/bin/true", `{"api_key":"`+testKey+`"}`)
	if _, _, stdout, _ := run(env, "--providers"); strings.TrimSpace(stdout) != `{"providers":[{"name":"brave","default":true,"ready":true}]}` {
		t.Errorf("stdout %s", stdout)
	}
}

func TestUsage(t *testing.T) {
	env, _ := testEnv(t, "/bin/true", `{"api_key":"`+testKey+`"}`)
	for _, args := range [][]string{{"-h"}, {"--help"}, {"help"}} {
		if code, _, stdout, stderr := run(env, args...); code != ExitOK || stdout != usage || stderr != "" {
			t.Errorf("%q: code %d", args, code)
		}
	}
	long := strings.Repeat("a", maxQueryBytes+1)
	for _, args := range [][]string{
		nil, {"  "}, {"--count", "0", "q"}, {"--count", "21", "q"}, {"--freshness", "pz", "q"},
		{"--timeout", "0s", "q"}, {"--timeout", "3m", "q"}, {"--site", "https://go.dev", "q"},
		{"--site", "", "q"}, {"--provider", "nope", "q"}, {"--nope", "q"}, {"--providers", "q"}, {long},
	} {
		code, resp, _, stderr := run(env, args...)
		if code != ExitUsage || resp.Error == nil || resp.Error.Code != CodeUsage || !strings.HasSuffix(stderr, usage) {
			t.Errorf("%q: code %d, %+v", args, code, resp.Error)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
