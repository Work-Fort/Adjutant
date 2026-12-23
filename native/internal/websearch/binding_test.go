// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	hivev1 "github.com/Work-Fort/Proto/gen/go/workfort/hive/v1"
)

// hiveEnv is testEnv (with a key in bx's own place, which Hive mode must not
// use) plus the variables the runner sets with Hive: the bindings and a
// credential folder. It returns the folder.
func hiveEnv(t *testing.T, bin string, bindings []*hivev1.ToolBinding) (Env, string) {
	t.Helper()
	env, _ := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
	dir := t.TempDir()
	vars := map[string]string{}
	for _, kv := range BindingsEnviron(true, bindings, dir) {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	base := env.Getenv
	env.Getenv = func(k string) string {
		if v, ok := vars[k]; ok {
			return v
		}
		return base(k)
	}
	return env, dir
}

// writeKey puts a plain key file at dir/ref/api-key.
func writeKey(t *testing.T, dir, ref, key string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ref), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ref, CredentialFile)
	if err := os.WriteFile(path, []byte(key), 0o400); err != nil {
		t.Fatal(err)
	}
	return path
}

func braveBinding(kind, ref string) *hivev1.ToolBinding {
	return &hivev1.ToolBinding{
		Tool:             BraveToolID,
		ToolAccountId:    "tac_0123456789abcdef",
		CredentialSource: &hivev1.ToolCredentialSource{Kind: kind, Ref: ref},
	}
}

func TestBindingsEnviron(t *testing.T) {
	if got := BindingsEnviron(false, []*hivev1.ToolBinding{braveBinding("file", "brave")}, "/x"); got != nil {
		t.Errorf("without Hive: %q", got)
	}
	got := BindingsEnviron(true, nil, "relative")
	want := []string{BindingsEnv + "={}", CredentialDirEnv + "=" + DefaultCredentialDir}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	got = BindingsEnviron(true, []*hivev1.ToolBinding{braveBinding("file", "brave")}, "/run/x")
	if !strings.Contains(got[0], `"tool_account_id":"tac_0123456789abcdef"`) || !strings.Contains(got[0], `"credential_source":{"kind":"file","ref":"brave"}`) {
		t.Errorf("bindings JSON %q", got[0])
	}
}

func TestHiveBindingPresent(t *testing.T) {
	bin, argsFile, _ := fakeBx(t, "cp \"$3\" \"$(dirname \"$0\")/config\"; cat <<'EOF'\n"+braveAnswer+"\nEOF")
	other := &hivev1.ToolBinding{Tool: "web-search.other", ToolAccountId: "tac_other", CredentialSource: &hivev1.ToolCredentialSource{Kind: "file", Ref: "other"}}
	env, dir := hiveEnv(t, bin, []*hivev1.ToolBinding{other, braveBinding("file", "brave-search")})
	writeKey(t, dir, "brave-search", "  "+testKey+"\n")
	code, resp, _, stderr := run(env, "go")
	if code != ExitOK || len(resp.Results) != 3 {
		t.Fatalf("code %d, results %d, stderr %q", code, len(resp.Results), stderr)
	}
	if want := "websearch: usage provider=brave tool=web-search.brave tool_account_id=tac_0123456789abcdef scope=invocation outcome=ok results=3\n"; stderr != want {
		t.Errorf("stderr %q\nwant %q", stderr, want)
	}
	// bx gets a private JSON config with the plain key, removed afterwards.
	args, _ := os.ReadFile(argsFile)
	lines := strings.Split(string(args), "\n")
	if len(lines) < 3 || lines[1] != "--config" {
		t.Fatalf("bx args %q", args)
	}
	if _, err := os.Stat(lines[2]); err == nil {
		t.Errorf("the temporary config %s is still there", lines[2])
	}
	if cfg, _ := os.ReadFile(filepath.Join(filepath.Dir(argsFile), "config")); string(cfg) != `{"api_key":"`+testKey+`"}` {
		t.Errorf("bx config %q", cfg)
	}
	if strings.Contains(stderr, testKey) {
		t.Error("the key reached stderr")
	}
	if code, _, out, _ := run(env, "--providers"); code != ExitOK || !strings.Contains(out, `"ready":true`) {
		t.Errorf("--providers: %d %s", code, out)
	}
}

// With Hive every problem with the binding fails closed: exit 77, bx never
// runs, no usage line, and the key in bx's own place is not used.
func TestHiveBindingFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct {
		bindings []*hivev1.ToolBinding
		raw      string // replaces the bindings JSON when set
		file     string // ref folder whose api-key to create
		key      string // its content, default testKey
		dirOnly  string // ref folder to create without a key
		want     string
	}{
		"absent":         {bindings: nil, want: "grants this agent no web-search.brave tool account"},
		"other tool":     {bindings: []*hivev1.ToolBinding{{Tool: "web-search.other", CredentialSource: &hivev1.ToolCredentialSource{Kind: "file", Ref: "brave"}}}, file: "brave", want: "no web-search.brave tool account"},
		"unknown kind":   {bindings: []*hivev1.ToolBinding{braveBinding("vault", "brave")}, file: "brave", want: `kind "vault"`},
		"no source":      {bindings: []*hivev1.ToolBinding{{Tool: BraveToolID, ToolAccountId: "tac_x"}}, want: `kind ""`},
		"missing file":   {bindings: []*hivev1.ToolBinding{braveBinding("file", "brave")}, want: "is not a readable file"},
		"bad ref slash":  {bindings: []*hivev1.ToolBinding{braveBinding("file", "sub/brave")}, want: "not a bare name"},
		"bad ref abs":    {bindings: []*hivev1.ToolBinding{braveBinding("file", "/etc/passwd")}, want: "not a bare name"},
		"bad ref dotdot": {bindings: []*hivev1.ToolBinding{braveBinding("file", "..")}, want: "not a bare name"},
		"bad ref dots":   {bindings: []*hivev1.ToolBinding{braveBinding("file", "a..b")}, want: "not a bare name"},
		"bad ref bslash": {bindings: []*hivev1.ToolBinding{braveBinding("file", `a\b`)}, want: "not a bare name"},
		"bad ref upper":  {bindings: []*hivev1.ToolBinding{braveBinding("file", "Brave")}, want: "not a bare name"},
		"empty key":      {bindings: []*hivev1.ToolBinding{braveBinding("file", "brave")}, file: "brave", key: " \n", want: "is not a readable file"},
		"two lines":      {bindings: []*hivev1.ToolBinding{braveBinding("file", "brave")}, file: "brave", key: "a\nb", want: "is not a readable file"},
		"folder no key":  {bindings: []*hivev1.ToolBinding{braveBinding("file", "brave")}, dirOnly: "brave", want: "is not a readable file"},
		"empty ref":      {bindings: []*hivev1.ToolBinding{braveBinding("file", "")}, want: "not a bare name"},
		"unreadable":     {raw: "not json", want: "not readable"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, argsFile, _ := fakeBx(t, "exit 0")
			env, dir := hiveEnv(t, bin, tc.bindings)
			if tc.raw != "" {
				base := env.Getenv
				env.Getenv = func(k string) string {
					if k == BindingsEnv {
						return tc.raw
					}
					return base(k)
				}
			}
			if tc.file != "" {
				key := tc.key
				if key == "" {
					key = testKey
				}
				writeKey(t, dir, tc.file, key)
			}
			if tc.dirOnly != "" {
				if err := os.MkdirAll(filepath.Join(dir, tc.dirOnly), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			code, resp, _, stderr := run(env, "go")
			if code != ExitKey || resp.Error == nil || resp.Error.Code != CodeNoKey || !strings.Contains(resp.Error.Message, tc.want) {
				t.Fatalf("code %d, error %+v, want %q", code, resp.Error, tc.want)
			}
			if _, err := os.Stat(argsFile); err == nil {
				t.Error("bx ran")
			}
			if strings.Contains(stderr, "usage provider=") || strings.Contains(stderr, testKey) {
				t.Errorf("stderr %q", stderr)
			}
		})
	}
}

// Without Hive (BindingsEnv unset) the fixed paths still apply.
func TestNoHiveUsesFixedPaths(t *testing.T) {
	bin, argsFile, _ := fakeBx(t, "cat <<'EOF'\n"+braveAnswer+"\nEOF")
	env, cfg := testEnv(t, bin, `{"api_key":"`+testKey+`"}`)
	if code, _, _, stderr := run(env, "go"); code != ExitOK || !strings.Contains(stderr, "tool_account_id=none") {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	if args, _ := os.ReadFile(argsFile); !strings.Contains(string(args), "--config\n"+cfg+"\n") {
		t.Errorf("bx args %q", args)
	}
}
