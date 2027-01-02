// SPDX-License-Identifier: Apache-2.0

package login

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const goodCreds = `{"claudeAiOauth":{"accessToken":"AT","refreshToken":"RT","expiresAt":99999999999999}}`

func script(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prog")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func start(t *testing.T, ctx context.Context, kind Kind, prog string) (*Session, string) {
	t.Helper()
	parent := t.TempDir()
	s, err := Start(ctx, Options{Kind: kind, Program: prog, TempParent: parent, LinkTimeout: 3 * time.Second, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(s.Close)
	return s, parent
}

func empty(t *testing.T, parent string) {
	t.Helper()
	es, _ := os.ReadDir(parent)
	if len(es) != 0 {
		t.Fatalf("left on disk: %d entries", len(es))
	}
}

func TestClaudeSuccessLinkInPiecesWithCodes(t *testing.T) {
	prog := script(t, `printf '\033[1mOpen \033[4mhttps://cla'
sleep 0.2
printf 'ude.ai/oauth/x?a=1\033[0m\n'
printf 'Paste code here if prompted > '
read ans
[ "$ans" = "the-code" ] || exit 2
mkdir -p "$CLAUDE_CONFIG_DIR"
printf '%s' '`+goodCreds+`' > "$CLAUDE_CONFIG_DIR/.credentials.json"
`)
	s, parent := start(t, context.Background(), KindClaude, prog)
	link, err := s.Link(context.Background())
	if err != nil || link != "https://claude.ai/oauth/x?a=1" {
		t.Fatalf("link %q %v", link, err)
	}
	if err := s.Answer("  the-code \n"); err != nil {
		t.Fatal(err)
	}
	if err := s.Answer("again"); !errors.Is(err, ErrAnswerRefused) {
		t.Fatalf("second answer: %v", err)
	}
	res, err := s.Result(context.Background())
	if err != nil || string(res) != goodCreds {
		t.Fatalf("result %v", err)
	}
	s.Close()
	s.Close()
	empty(t, parent)
}

func TestAntigravityKeepsInputOpenWhileWaiting(t *testing.T) {
	prog := script(t, `echo "Go to https://accounts.google.com/o/oauth2/auth?x=1 and paste the code"
read ans || { echo "login cancelled"; exit 1; }
mkdir -p "$HOME/.gemini/antigravity-cli"
echo "tok-$ans" > "$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
`)
	s, parent := start(t, context.Background(), KindAntigravity, prog)
	if _, err := s.Link(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond) // input must still be open
	if err := s.Answer("http://localhost:1/cb?code=abc"); err != nil {
		t.Fatal(err)
	}
	res, err := s.Result(context.Background())
	if err != nil || !strings.HasPrefix(string(res), "tok-") {
		t.Fatalf("result %v", err)
	}
	s.Close()
	empty(t, parent)
}

func TestValidLink(t *testing.T) {
	c := kinds[KindClaude].hosts
	g := kinds[KindAntigravity].hosts
	long := "https://claude.ai/" + strings.Repeat("a", 4100)
	cases := []struct {
		link  string
		hosts []string
		ok    bool
	}{
		{"https://claude.ai/x", c, true},
		{"https://console.anthropic.com/x", c, true},
		{"https://claude.com/x", c, true},
		{"https://accounts.google.com/x", g, true},
		{"https://claude.ai.evil.com/x", c, false},
		{"https://evilclaude.ai/x", c, false},
		{"http://claude.ai/x", c, false},
		{"https://user:pw@claude.ai/x", c, false},
		{"https://claude.ai@evil.com/x", c, false},
		{"https://claude.ai:8443/x", c, false},
		{"https://accounts.google.com/x", c, false},
		{"https://claude.ai/x", g, false},
		{long, c, false},
	}
	for _, tc := range cases {
		if got := validLink(tc.link, tc.hosts); got != tc.ok {
			t.Errorf("%.40s: got %v", tc.link, got)
		}
	}
}

func TestAnswerChecks(t *testing.T) {
	for name, a := range map[string]string{
		"empty": "  ", "control": "ab\x01c", "inner newline": "a\nb", "too long": strings.Repeat("x", maxAnswer+1),
	} {
		if _, ok := cleanAnswer(a); ok {
			t.Errorf("%s accepted", name)
		}
	}
	if a, ok := cleanAnswer(strings.Repeat("x", maxAnswer)); !ok || len(a) != maxAnswer {
		t.Error("8 KiB refused")
	}
}

func TestLinkFailures(t *testing.T) {
	cases := map[string]struct {
		body string
		want error
	}{
		"wrong host":   {`echo "https://evil.example/SECRETLINK"; sleep 5`, ErrLinkRefused},
		"incomplete":   {`printf 'https://claude.ai/never-finished'; sleep 5`, ErrNoLink},
		"no link":      {`echo "hello SECRETOUT"; sleep 5`, ErrNoLink},
		"ended early":  {`echo "SECRETOUT no link"; exit 0`, ErrEndedEarly},
		"cancelled by": {`sleep 5`, ErrCancelled},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			parent := t.TempDir()
			limit := 30 * time.Second // ample for a slow machine
			if tc.want == ErrNoLink {
				limit = 700 * time.Millisecond
			}
			s, err := Start(ctx, Options{Kind: KindClaude, Program: script(t, tc.body), TempParent: parent, LinkTimeout: limit})
			if err != nil {
				t.Fatal(err)
			}
			if name == "cancelled by" {
				time.AfterFunc(200*time.Millisecond, cancel)
			}
			_, err = s.Link(ctx)
			noSecret(t, err, tc.want)
			s.Close()
			empty(t, parent)
		})
	}
}

func noSecret(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
	for _, txt := range []string{err.Error(), fmt.Sprintf("%+v %#v %v", err, err, err)} {
		if strings.Contains(txt, "SECRET") || strings.Contains(txt, "evil") {
			t.Fatalf("error leaks: %q", txt)
		}
	}
}

func TestResultFailures(t *testing.T) {
	link := `echo "https://claude.ai/x SECRETOUT"; `
	cases := map[string]struct {
		kind Kind
		body string
		want error
	}{
		"failed":          {KindClaude, link + `exit 3`, ErrProgramFailed},
		"no file":         {KindClaude, link + `exit 0`, ErrNoSignIn},
		"expired":         {KindClaude, link + `printf '%s' '{"claudeAiOauth":{"accessToken":"SECRETFILE","refreshToken":"r","expiresAt":1}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"`, ErrNoSignIn},
		"not json":        {KindClaude, link + `echo SECRETFILE > "$CLAUDE_CONFIG_DIR/.credentials.json"`, ErrNoSignIn},
		"missing refresh": {KindClaude, link + `printf '%s' '{"claudeAiOauth":{"accessToken":"SECRETFILE","expiresAt":99999999999999}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"`, ErrNoSignIn},
		"agy empty":       {KindAntigravity, `echo "https://accounts.google.com/x "; mkdir -p $HOME/.gemini/antigravity-cli; : > $HOME/.gemini/antigravity-cli/antigravity-oauth-token`, ErrNoSignIn},
		"timed out":       {KindClaude, link + `sleep 5`, ErrTimedOut},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			limit := 30 * time.Second // ample for a slow machine
			if tc.want == ErrTimedOut {
				limit = time.Second
			}
			s, err := Start(context.Background(), Options{Kind: tc.kind, Program: script(t, tc.body), TempParent: parent, Timeout: limit})
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Result(context.Background())
			noSecret(t, err, tc.want)
			s.Close()
			empty(t, parent)
		})
	}
}

func TestAnswerRefusedLeaksNothing(t *testing.T) {
	s, parent := start(t, context.Background(), KindClaude, script(t, `echo "https://claude.ai/x "; sleep 5`))
	if _, err := s.Link(context.Background()); err != nil {
		t.Fatal(err)
	}
	noSecret(t, s.Answer("SECRETANSWER\x01"), ErrAnswerRefused)
	if err := s.Answer("fine"); err != nil {
		t.Fatalf("a refused answer must not use up the one answer: %v", err)
	}
	s.Close()
	empty(t, parent)
}

func TestProgramMissing(t *testing.T) {
	parent := t.TempDir()
	for _, p := range []string{"", filepath.Join(parent, "nope"), parent} {
		if _, err := Start(context.Background(), Options{Kind: KindClaude, Program: p, TempParent: parent}); !errors.Is(err, ErrProgramMissing) {
			t.Fatalf("%q: %v", p, err)
		}
	}
	empty(t, parent)
}

func TestCloseKillsIgnoredTermAndChildren(t *testing.T) {
	termGrace = 200 * time.Millisecond
	t.Cleanup(func() { termGrace = 2 * time.Second })
	pids := filepath.Join(t.TempDir(), "pids")
	prog := script(t, `trap '' TERM
sleep 300 &
echo $! > `+pids+`
echo $$ >> `+pids+`
echo "https://claude.ai/x "
while true; do sleep 1; done
`)
	s, parent := start(t, context.Background(), KindClaude, prog)
	if _, err := s.Link(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(pids)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	for _, f := range strings.Fields(string(b)) {
		pid, _ := strconv.Atoi(f)
		deadline := time.Now().Add(2 * time.Second)
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			// a zombie is acceptable only if reparented; it must not run
			if st, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); !strings.Contains(string(st), ") Z") {
				t.Fatalf("pid %d still alive", pid)
			}
		}
	}
	empty(t, parent)
}

func TestContextEndClosesAndCleans(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s, parent := start(t, ctx, KindClaude, script(t, `echo "https://claude.ai/x "; sleep 30`))
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := s.Result(ctx)
	noSecret(t, err, ErrCancelled)
	s.Close()
	empty(t, parent)

	dctx, dcancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer dcancel()
	s2, p2 := start(t, context.Background(), KindClaude, script(t, `sleep 30`))
	_, err = s2.Result(dctx)
	noSecret(t, err, ErrTimedOut)
	s2.Close()
	empty(t, p2)

	done, stop := context.WithCancel(context.Background())
	stop()
	if _, err := Start(done, Options{Kind: KindClaude, Program: "/bin/true", TempParent: t.TempDir()}); !errors.Is(err, ErrCancelled) {
		t.Fatalf("Start with done ctx: %v", err)
	}
}

func TestEnvironment(t *testing.T) {
	for k, v := range map[string]string{
		"HIVE_TOKEN": "s1", "FLOW_KEY": "s2", "SHARKFIN_KEY": "s3", "ADJUTANT_X": "s4",
		"ANTHROPIC_API_KEY": "s5", "GITHUB_TOKEN": "s6", "HOME": "/home/parent-secret-home",
		"PATH": "/usr/bin:/bin", "HTTPS_PROXY": "http://proxy.invalid:3128", "LANG": "C.UTF-8",
	} {
		t.Setenv(k, v)
	}
	out := filepath.Join(t.TempDir(), "env")
	prog := script(t, `env > `+out+`
echo "https://claude.ai/x "
sleep 1
`)
	s, parent := start(t, context.Background(), KindClaude, prog)
	if _, err := s.Link(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	env := string(b)
	for _, bad := range []string{"HIVE_", "FLOW_", "SHARKFIN_", "ADJUTANT_", "API_KEY", "GITHUB_TOKEN", "parent-secret-home", "s1", "s5"} {
		if strings.Contains(env, bad) {
			t.Errorf("environment has %q", bad)
		}
	}
	for _, want := range []string{"PATH=/usr/bin:/bin", "HTTPS_PROXY=", "LANG=C.UTF-8", "TERM=dumb",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent", "HOME=" + parent, "TMPDIR=" + parent, "CLAUDE_CONFIG_DIR=" + parent,
		"XDG_CONFIG_HOME=" + parent, "XDG_CACHE_HOME=", "XDG_DATA_HOME=", "XDG_STATE_HOME="} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q", want)
		}
	}
	st, err := os.Stat(s.home)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("home mode: %v %v", st, err)
	}
	s.Close()
	empty(t, parent)
}

func TestOutputCapped(t *testing.T) {
	prog := script(t, `echo "https://claude.ai/x "
head -c 300000 /dev/zero | tr '\0' 'a'
echo done
`)
	s, parent := start(t, context.Background(), KindClaude, prog)
	if _, err := s.Link(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.exitedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("program blocked on full pipe")
	}
	<-s.readerDone
	s.mu.Lock()
	n := len(s.buf)
	s.mu.Unlock()
	if n > maxOutput {
		t.Fatalf("buffer %d", n)
	}
	s.Close()
	empty(t, parent)
}

func TestCleanUp(t *testing.T) {
	parent, victim := t.TempDir(), t.TempDir()
	keep := filepath.Join(victim, "keep")
	os.WriteFile(keep, []byte("x"), 0o600)
	home := filepath.Join(parent, HomePrefix+"abc")
	os.MkdirAll(filepath.Join(home, "sub"), 0o700)
	os.Symlink(victim, filepath.Join(home, "sub", "link"))
	os.Symlink(victim, filepath.Join(parent, HomePrefix+"link"))
	other := filepath.Join(parent, "other")
	os.Mkdir(other, 0o700)
	os.WriteFile(filepath.Join(parent, HomePrefix+"file"), nil, 0o600)

	if n := CleanUp(parent); n != 1 {
		t.Fatalf("removed %d", n)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Error("home left")
	}
	for _, p := range []string{keep, other, filepath.Join(parent, HomePrefix+"link"), filepath.Join(parent, HomePrefix+"file")} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("touched %s", filepath.Base(p))
		}
	}
	if CleanUp(filepath.Join(parent, "missing")) != 0 {
		t.Error("missing parent")
	}
}

func TestCopilotDeviceLinkAndCode(t *testing.T) {
	prog := script(t, `[ "$1 $2" = "login --device-code" ] || exit 3
printf 'To authenticate, visit https://github.com/login/device and enter code AB'
sleep 0.2
printf 'CD-12EF\nWaiting for authorization...\n'
mkdir -p "$HOME/.copilot"
printf '{"copilot_tokens":{"https://github.com:u":"ghu_tok123"},"other":"x"}' > "$HOME/.copilot/config.json"
`)
	s, parent := start(t, context.Background(), KindCopilot, prog)
	link, err := s.Link(context.Background())
	if err != nil || link != "https://github.com/login/device" || s.UserCode() != "ABCD-12EF" {
		t.Fatalf("link %q code %q %v", link, s.UserCode(), err)
	}
	if s.NeedsAnswer() {
		t.Fatal("copilot needs no answer")
	}
	if err := s.Answer("x"); !errors.Is(err, ErrAnswerRefused) {
		t.Fatalf("answer: %v", err)
	}
	res, err := s.Result(context.Background())
	if err != nil || string(res) != "ghu_tok123\n" {
		t.Fatalf("result %q %v", res, err)
	}
	s.Close()
	empty(t, parent)
}

// The text is that of grok 1.0.122 without a terminal.
func TestGrokDeviceLinkAndCode(t *testing.T) {
	signIn := `{"https://auth.x.ai::client":{"key":"at","auth_mode":"oidc","refresh_token":"rt","expires_at":"2099-01-01T00:00:00Z"}}`
	prog := script(t, `[ "$*" = "login --device-auth" ] && [ "$GROK_DISABLE_AUTOUPDATER" = 1 ] && [ -z "$XAI_API_KEY$GROK_HOME" ] || exit 3
printf 'To sign in, open this URL:\n\n  https://accounts.x.ai/oauth2/device?user_code=WCYM-AC3B\n\nConfirm this code in your browser:\n\n  WCYM-AC3B\n\nWaiting...\n'
mkdir -p "$HOME/.grok"
printf '%s' '`+signIn+`' > "$HOME/.grok/auth.json"
`)
	t.Setenv("XAI_API_KEY", "xai-ambient")
	t.Setenv("GROK_HOME", "/other")
	s, parent := start(t, context.Background(), KindGrok, prog)
	link, err := s.Link(context.Background())
	if err != nil || link != "https://accounts.x.ai/oauth2/device?user_code=WCYM-AC3B" {
		t.Fatalf("link %q, %v", link, err)
	}
	if s.UserCode() != "WCYM-AC3B" || s.NeedsAnswer() {
		t.Fatalf("code %q, needs answer %v", s.UserCode(), s.NeedsAnswer())
	}
	got, err := s.Result(context.Background())
	if err != nil || string(got) != signIn {
		t.Fatalf("result: %v", err)
	}
	s.Close()
	empty(t, parent)
	if validLink("https://evilx.ai/device", kinds[KindGrok].hosts) || validLink("https://x.ai.example/device", kinds[KindGrok].hosts) {
		t.Error("grok hosts")
	}
}

func TestCopilotLinkWithoutCodeEndsEarly(t *testing.T) {
	prog := script(t, `echo "visit https://github.com/login/device"`)
	s, _ := start(t, context.Background(), KindCopilot, prog)
	if _, err := s.Link(context.Background()); !errors.Is(err, ErrEndedEarly) {
		t.Fatalf("link: %v", err)
	}
}

func TestCopilotTokenExtraction(t *testing.T) {
	cases := map[string]bool{
		`{"copilot_tokens":{"h:u":"gho_abc"}}`:                 true,
		`{"copilot_tokens":{"h:u":"github_pat_11AB_cd"}}`:      true,
		`{"copilot_tokens":{"h:u":"gho_abc","h:v":"gho_abc"}}`: true,
		`{"copilot_tokens":{"h:u":"gho_abc","h:v":"ghu_def"}}`: false, // which one?
		`{"copilot_tokens":{"h:u":"ghp_classic"}}`:             false,
		`{"copilot_tokens":{}}`:                                false,
		`{"copilot_tokens":{"h:u":""}}`:                        false,
		`not json`:                                             false,
		`{"copilot_tokens":{"h:u":"gho_abc def"}}`:             false,
	}
	for in, ok := range cases {
		out, got := extractCopilotToken([]byte(in))
		if got != ok {
			t.Errorf("%s: got %v", in, got)
		}
		if got && !kinds[KindCopilot].check(out, time.Now()) {
			t.Errorf("%s: extracted token fails the check", in)
		}
	}
	if validLink("https://evilgithub.com/login/device", kinds[KindCopilot].hosts) || !validLink("https://api.github.com/x", kinds[KindCopilot].hosts) {
		t.Error("copilot hosts")
	}
}
