// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHidesSecretFormats(t *testing.T) {
	const s = "Zq9secretZq9"
	pem := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbn" + s + "\nAAAA\n-----END OPENSSH PRIVATE KEY-----"
	for _, text := range []string{
		"https://user:" + s + "@host/x", "https://" + s + "@host/x", "https://u:a/b@" + s + "@host/x",
		"postgres://u:" + s + "@db:5432/x",
		"curl -H 'Authorization: Bearer " + s + "' x", `curl -H "authorization: token ` + s + `"`, "Proxy-Authorization: Basic " + s + " " + s,
		`{"Authorization":"Bearer ` + s + `"}`, "X-Api-Key: " + s, "PRIVATE-TOKEN: " + s, "Cookie: a=b; session=" + s,
		"bearer " + s, "Basic " + s + s,
		"x --password " + s, "x --password=" + s, "x --password '" + s + " " + s + "'", `x --api-key "a\"` + s + `"`, "x --token\t" + s, "x -password " + s,
		"TOKEN=" + s, "export GH_TOKEN='" + s + "'", "MY_API_KEY=" + s, "SIGNING_KEY=" + s, "PGPASSWORD=" + s + " psql", "MYSQL_PWD=" + s,
		"password: " + s, `password: ab"` + s, `password="` + s, "PASSWORD='x'" + s, `password=a\"` + s, `"client_secret": "` + s + `"`, `{\"password\":\"` + s + `\"}`, "api_key := " + s, "db_password = \"" + s + "\"",
		"curl -u me:" + s + " x", "curl --user 'me:" + s + "' x", "sshpass -p " + s + " ssh x", "https://x/?key=" + s + "&a=b",
		"sfk_" + s, "hvk_" + s, "flk_" + s, "ghp_" + s, "gho_" + s, "github_pat_" + s, "glpat-" + s,
		"sk-" + s, "sk-ant-api03-" + s, "(sk-proj-" + s + ")", "npm_" + s, "xoxb-" + s,
		"AKIA" + "ABCDEFGHIJKL" + "\x00MNOP " + "TOKEN=" + s, "AIzaSy" + s + s, "ya29." + s, "GOCSPX-" + s, "1//0" + s + s,
		"eyJhbGciOi" + s + ".eyJzdWIi" + s + "." + s,
		pem, "echo '" + pem + "' > key", pem[:60], "b3Blbn" + s + "\nAAAA\n-----END RSA PRIVATE KEY-----", strings.ReplaceAll(pem, "\n", `\n`),
		"TOK\x1b[0mEN=" + s, "sf​k_" + s, "pass\x00word: " + s,
	} {
		r := New(Options{})
		if got := r.filter("before " + text + "\nafter"); strings.Contains(got, s) || strings.Contains(got, "AKIA") || !strings.Contains(got, hidden) || !strings.HasSuffix(got, "\nafter") && !strings.HasPrefix(text, "-----") && !strings.Contains(text, "-----BEGIN") {
			t.Errorf("%q: %q", text, got)
		}
	}
}

// Forms that agents use in messages and commands. The value is not known and has
// no known format.
func TestHidesUnknownValues(t *testing.T) {
	const x = "Xq7Lm2Rt9Kp4Wz8Nc3"
	for _, text := range []string{
		// Markdown around the name and the value.
		"**Token:** X", "**Token**: X", "- **API key:** X", "* __Token:__ X", "__Token__: X", "*Token:* X", "_Password_: X", "~~Token:~~ X",
		"**Token:** **X**", "**Token:** `X`", "**Token: X**", "`API_KEY`: `X`", "**`API_KEY`**: X", "`TOKEN=X`", "Token: _X_", "Token: **X**",
		"API key: X", "Private key = X", "<b>Token:</b> X", "password: `X and more`",
		"| API key | X |", "| **API key** | `X` |", "|Token|X|", "| Password: | X | admin |", "| API key (prod) | `X` |", "| db | password | X |",
		"| Name | Token |\n|---|---|\n| ci | X |\n| prod | `X` |",
		"Token:\n\n```\nX\n```", "Password:\n    X", "The token is:\n- X",
		// Sentences.
		"password `X` works", "password 'X' works", "the password is X", "The password is X.", "the password is now X, so", "password X", "token (X)",
		"I set the password to X", "password was changed to `X`", "Token for CI: X", "the token I generated is X", "**Password** X", "secret password X", "Password: it is X",
		"the API key is X", "the token = X", "Token: it is X", "Token – X", "token → X", "token -> X", "[token](X)", "Credentials: admin / X", "`X` is the password", "use X as the new API key",
		// Options and arguments.
		"docker login -p X", "docker login -u me -p X registry.example", "podman login -pX", "docker --config d login -p=X", "docker login \\\n  -u me \\\n  -p 'X'",
		"mysql -pX", "mysql -u root -pX db", "mysqldump -h 'a;b' -p'X' db", "mariadb -pX", "mongosh -u me -p X",
		"redis-cli -a X", "redis-cli -h h -p 6379 -a X ping", "redis-cli --pass X", "valkey-cli -a 'X'",
		"aws configure set aws_secret_access_key X", "aws configure set --profile p aws_secret_access_key X", "aws configure set profile.p.aws_session_token X",
		"npm config set //r.example/:_authToken X", "git config --global github.token X",
		// A secret on stdin.
		"echo X | docker login -u me --password-stdin", "echo X | docker login ... --password-stdin", "echo -n 'X' | docker login --password-stdin r", "printf '%s\\n' \"X\" | gh auth login --with-token",
		"echo a; echo X | tr -d '\\n' | helm registry login --password-stdin", "echo building | tee log; echo X | docker login --password-stdin",
		"echo X \\\n | docker login --password-stdin", "bash -c \"echo X | gh auth login --with-token\"",
		"gh auth login --with-token <<< X", "docker login --password-stdin <<<\"X\"", "gh auth login --with-token < <(echo X)", "docker <<<X login --password-stdin", "gh auth login --with-token <<EOF\nX\nEOF",
		// URLs.
		"https://b.example/o?X-Amz-Date=1&X-Amz-Signature=X", "https://x/?X-Goog-Signature=X&a=b", "https://x/?accessToken=X", "https://x/?a=b&amp;client_secret=X", "https://x/?subscription-key=X",
		"https://hooks.slack.com/services/T01/B02/X", "curl -d '{}' 'https://hooks.slack.com/services/T01/B02/X'", "https://discord.com/api/webhooks/123/X",
		"https://api.telegram.org/bot12:X/sendMessage",
	} {
		r := New(Options{})
		for _, in := range []string{text, "Done.\n" + text + "\nBye.", "I ran `" + text + "` there."} {
			if strings.HasPrefix(text, "|") && strings.HasPrefix(in, "I ran") {
				continue // not a table
			}
			in = strings.ReplaceAll(in, "X", x)
			in = strings.NewReplacer(x+"-", "X-", "/?"+x, "/?X").Replace(in)
			if got := r.filter(in); strings.Contains(got, x[1:]) || !strings.Contains(got, hidden) {
				t.Errorf("%q became %q", in, got)
			}
		}
	}
}

func TestKeepsOrdinaryText(t *testing.T) {
	r := New(Options{})
	for _, text := range []string{
		"go test -race ./internal/token/...", "git push -u origin feat/token-rotation", "Fixed the key handling; basic tests pass.",
		"see https://git.example:8443/a/b#L3 and #adjutant#497", "git@git.example:a/b.git", "risk-based task-force desk-checking",
		"   1111111..2222222  feat/a -> feat/a", "docker run -u 1000 x",
		"Fixed the token limit: 4096 tokens", "go test ./internal/secrets -run TestKey", "Pushed 1a2b3c4 to feat/token-sharing.", "sed -n 1,5p internal/auth/token.go",
		"The token is read in `internal/auth/token_v2_test.go`.", "the password is wrong", "The secret filter is in acp/internal/workrecord/filter.go now",
		"docker run -p 8080:80 x", "docker compose -p test up", "mysql -P 3306 -p db", "mkdir -p a/b", "redis-cli -p 6379 ping", "echo done | tee log", "cat key | docker login --password-stdin",
		"| File | State |\n|---|---|\n| token.go | 1a2b3c4 |", "| Token handling | fixed |", "| Step | Commit |\n| a | 1a2b3c4d5e6f |",
		"aws configure set region eu-west-1", "I updated the secret filter to v1.26.12-rc1", "The API key file is /etc/app/keys/api_key_v2.pem", "The token test is in filter_test.go:120", "Added TestTokenRotation2024 and password tests.",
		"git push accepted: branch token-fix, commit 1a2b3c4d5e6f", "feat/token-fix -> feat/token-fix", "wi_f0ae404b is the token item", "git config user.name me", "https://x/?page=2&keyword=a", "Set the token limit and the key size.",
	} {
		if got := r.filter(text); got != text {
			t.Errorf("%q became %q", text, got)
		}
	}
}

// What is around a secret stays readable.
func TestKeepsTextAroundSecrets(t *testing.T) {
	r := New(Options{})
	for text, want := range map[string]string{
		`curl -H "X-Api-Key: abcdef" -d "x" u`:             `curl -H "X-Api-Key: [redacted]" -d "x" u`,
		`curl -H 'Authorization: Bearer abcdef' u`:         `curl -H 'Authorization: [redacted]' u`,
		`GH_TOKEN="a b" git push origin x`:                 `GH_TOKEN=[redacted] git push origin x`,
		`{"token":"abc","user":"me"}`:                      `{"token":[redacted],"user":"me"}`,
		`x --password abc --verbose`:                       `x --password [redacted] --verbose`,
		`git clone https://me:abc@h/a.git && make`:         `git clone https://[redacted]@h/a.git && make`,
		"**Token:** abc and":                               "**Token:** [redacted] and",
		"| API key | `abc123` | prod |":                    "| API key | `[redacted]` | prod |",
		"docker login -u me -p abc r.example && make":      "docker login -u me -p [redacted] r.example && make",
		"echo abc | docker login --password-stdin r":       "echo [redacted] | docker login --password-stdin r",
		"the password is abcdef123456. Then":               "the password is [redacted]. Then",
		`see sk-ant-api03-abcdefgh, ghp_abcdefghijklmnop.`: `see [redacted], [redacted].`,
	} {
		if got := r.filter(text); got != want {
			t.Errorf("%q became %q, want %q", text, got, want)
		}
	}
}

func TestHidesKnownValues(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("TEST_WR_TOKEN", "from environment")
	t.Setenv("TEST_WR_MAX_TOKENS", "128000")
	t.Setenv("TEST_WR_KEY_FILE", write("envfile", "from-env-file\n"))
	t.Setenv("TEST_WR_DSN", "db://u:p%40ssw0rd@h/x")
	cred := write("cred.json", `{"o":{"accessToken":"json-access-1","refresh_token":"json-refresh-1","tokenType":"Bearer","scopes":["ordinary"]}}`)
	key := write("key", "-----BEGIN X-----\nMIIbodyline1\nMIIbodyline2\n-----END X-----\n")
	r, _ := newTest(t, Options{})
	r.AddSecrets([]string{"conf/ig+value", "short", ""}, []string{cred, key, filepath.Join(dir, "missing"), dir})

	gone := []string{"from environment", "from-env-file", "p@ssw0rd", "json-access-1", "json-refresh-1", "MIIbodyline2", "conf/ig+value", url.QueryEscape("conf/ig+value")}
	for _, s := range gone {
		if got := r.filter("a " + s + " b"); got != "a "+hidden+" b" {
			t.Errorf("%q: %q", s, got)
		}
	}
	for _, s := range []string{"128000", "short", "ordinary", "Bearer"} {
		if got := r.filter(s); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}

	// The current and the earlier value after a rotation.
	write("cred.json", `{"accessToken":"json-access-2"}`)
	r.secrets.refresh(5 * time.Second)
	if got := r.filter("json-access-1 json-access-2"); got != hidden+" "+hidden {
		t.Errorf("after a rotation: %q", got)
	}
}

// Cutting comes after the filter, so it cannot hide a part of a secret from it.
func TestSecretAcrossTheCut(t *testing.T) {
	const secret = "abcdefghijklmnopqrstuvwxyz0123456789"
	for pad := 150; pad < 215; pad++ {
		r, out := newTest(t, Options{})
		r.AddSecrets([]string{secret}, nil)
		run(r, "1", strings.Repeat("x", pad)+" "+secret+" "+secret, 1, "")
		leak(t, out.String(), secret)
	}
	for pad := 1900; pad < 2100; pad += 7 {
		r, out := newTest(t, Options{})
		r.AddSecrets([]string{secret}, nil)
		r.TurnStarted()
		r.Text(strings.Repeat("x", pad) + " " + secret + strings.Repeat(" y", 4000) + secret + " " + strings.Repeat("z", pad))
		r.Finish()
		leak(t, out.String(), secret)
	}
	// Where a very long message lost its middle.
	for _, pad := range []int{0, 5, 18, 30} {
		r, out := newTest(t, Options{})
		r.AddSecrets([]string{secret}, nil)
		r.TurnStarted()
		r.Text(strings.Repeat("\x00", maxTextBytes-18-pad) + strings.Repeat("a", pad) + secret + strings.Repeat("b ", 200000) + secret)
		r.Finish()
		leak(t, out.String(), secret)
	}
}

func leak(t *testing.T, out, secret string) {
	t.Helper()
	for i := 0; i+6 <= len(secret); i++ {
		if strings.Contains(out, secret[i:i+6]) {
			t.Fatalf("%q was printed:\n%s", secret[i:i+6], out)
		}
	}
}

func TestTailStartsWithAWholeLine(t *testing.T) {
	long := strings.Repeat("x", 100) + "\n"
	text := strings.Repeat(long, 1000) + "end"
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{Tail(text), ReadTail(path)} {
		if len(got) > maxOutputBytes || !strings.HasPrefix(got, long) || !strings.HasSuffix(got, "end") {
			t.Errorf("%d bytes, starting %.120q", len(got), got)
		}
	}
	if ReadTail(filepath.Dir(path)) != "" || ReadTail(path+"x") != "" || Tail("a") != "a" {
		t.Error("unexpected output")
	}
}

// The time grows with the length of the text, not with its square: some of the
// patterns look ahead a long way. The CPU time of a text is compared with that
// of an eighth of it, so the speed and the load of the machine do not matter.
func TestFilterIsFast(t *testing.T) {
	const factor = 8
	for i, part := range []string{
		"some text with token handling and /a/path=1 ", "token ", "token is ", "token\n", "password `x` ", "| token | x1 ", "| token | x1 |\n",
		"echo a | ", "echo ", "docker login ", "docker ", "mysql ", "redis-cli ", "--with-token ", "--with-token <<", "<<<a ", "git config ", "a: **", "'\"`", "x",
	} {
		size := 2 * maxTextBytes
		if i > 0 {
			size /= 8 // the race detector makes it about 20 times slower
		}
		small := min(filterTime(t, part, size/factor), filterTime(t, part, size/factor))
		large := filterTime(t, part, size)
		t.Logf("%q: %s, %s for %d times the text: %.1f", part, small, large, factor, float64(large)/float64(small))
		// Linear is factor, quadratic is factor*factor.
		if large > 3*factor*small+20*time.Millisecond {
			t.Errorf("%q took %s, and %s for %d times the text", part, small, large, factor)
		}
	}
}

// filterTime is the CPU time of the filter for size bytes of part.
func filterTime(t *testing.T, part string, size int) time.Duration {
	t.Helper()
	r, _ := newTest(t, Options{})
	r.TurnStarted()
	r.Text(strings.Repeat(part, size/len(part)))
	start := cpuTime(t)
	r.Finish()
	return cpuTime(t) - start
}

// cpuTime is the CPU time this process has used.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}
