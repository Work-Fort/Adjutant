// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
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

func TestKeepsOrdinaryText(t *testing.T) {
	r := New(Options{})
	for _, text := range []string{
		"go test -race ./internal/token/...", "git push -u origin feat/token-rotation", "Fixed the key handling; basic tests pass.",
		"see https://git.example:8443/a/b#L3 and #adjutant#497", "git@git.example:a/b.git", "risk-based task-force desk-checking",
		"   1111111..2222222  feat/a -> feat/a", "docker run -u 1000 x",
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

func TestFilterIsFast(t *testing.T) {
	r, _ := newTest(t, Options{})
	r.TurnStarted()
	r.Text(strings.Repeat("some text with token handling and /a/path=1 ", 20000))
	start := time.Now()
	r.Finish()
	if d := time.Since(start); d > 5*time.Second { // about 0.1 s without -race
		t.Errorf("took %s", d)
	}
	t.Log(time.Since(start))
}
