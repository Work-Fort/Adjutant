// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/toolsock"
)

// runMainEnv makes the test binary run main instead of the tests.
const runMainEnv = "ADJUTANT_TEST_RUN_MAIN"

// runAsAdjutant runs this binary under the name adjutant, in an empty folder
// and with no environment but env.
func runAsAdjutant(t *testing.T, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runAs(t, "adjutant", env, args...)
}

// runAs runs this binary under the name name (argv[0]).
func runAs(t *testing.T, name string, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe)
	cmd.Args = append([]string{name}, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append([]string{runMainEnv + "=1"}, env...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), errOut.String()
}

func skillNames(t *testing.T, env ...string) []string {
	t.Helper()
	code, out, errOut := runAsAdjutant(t, env, "skills", "list")
	if code != 0 || errOut != "" {
		t.Fatalf("skills list: code %d, stderr %q", code, errOut)
	}
	var names []string
	for line := range strings.Lines(out) {
		name, _, _ := strings.Cut(line, "\t")
		names = append(names, name)
	}
	return names
}

func TestSkillsNeedNoConfiguration(t *testing.T) {
	want := []string{"adjutant-background-jobs", "adjutant-flow-worker", "adjutant-runtime", "adjutant-schedules", "adjutant-web-search"}
	for _, env := range [][]string{
		nil,
		{"FLOW_WORK_ITEM_ID=wi_1", "FLOW_URL=https://flow.invalid", "FLOW_WORKER_OUTPUT=invalid"},
		{"HIVE_URL=https://hive.invalid", "ADJUTANT_PROXY_FILE=/nonexistent", "ADJUTANT_STATE_DIR=/nonexistent"},
	} {
		names := skillNames(t, env...)
		if !slices.Equal(names, want) {
			t.Errorf("%q: skills %q, want %q", env, names, want)
		}
		for _, name := range names {
			if code, out, errOut := runAsAdjutant(t, env, "skills", "show", name); code != 0 || !strings.HasPrefix(out, "---\nname: "+name+"\n") || errOut != "" {
				t.Errorf("%q: show %s: code %d, stderr %q", env, name, code, errOut)
			}
		}
	}
	for _, tc := range []struct {
		args []string
		code int
	}{{[]string{"skills"}, 0}, {[]string{"skills", "--help"}, 0}, {[]string{"skills", "show", "nope"}, 1}, {[]string{"skills", "show"}, 2}} {
		if code, _, _ := runAsAdjutant(t, nil, tc.args...); code != tc.code {
			t.Errorf("%q: code %d, want %d", tc.args, code, tc.code)
		}
	}
}

// TestOtherCommands checks that the commands next to skills are still reached.
func TestOtherCommands(t *testing.T) {
	// Not the defaults, where the runner of the machine listens.
	dir := t.TempDir()
	env := []string{"ADJUTANT_STATE_DIR=" + dir, toolsock.EnvPath + "=" + filepath.Join(dir, "tools.sock")}
	for _, tc := range []struct {
		args []string
		code int
		want string // in stdout or stderr
	}{
		{[]string{"version"}, 0, "\n"},
		{[]string{"drain", "--help"}, 0, "adjutant skills list"},
		{[]string{"drain", "--status"}, 1, "runner unreachable"},
		{[]string{"cron", "--help"}, 0, "adjutant skills"},
		{[]string{"cron", "list"}, 1, "runner unreachable"},
		{[]string{"cron", "add"}, 2, "adjutant cron: give exactly one of"},
		{[]string{"bg", "--help"}, 0, "Usage: adjutant bg"},
		{[]string{"bg", "list"}, 1, "runner unreachable"},
		{[]string{"bg", "make"}, 2, "the command goes after --"},
		{[]string{"check", "--help"}, 0, "check-timeout"},
		{[]string{"check", "--check-timeout", "0s"}, 2, `"result":"failed"`},
		{[]string{"websearch", "--help"}, 0, "adjutant-web-search"},
		{[]string{"websearch"}, 2, `"code":"usage"`},
		{[]string{"websearch", "--providers"}, 0, `"name":"brave"`},
		{[]string{"--help"}, 0, "adjutant websearch --help"},
		{[]string{"--help"}, 0, "adjutant skills list"},
		{[]string{"skill"}, 2, "adjutant skills list"},
	} {
		code, out, errOut := runAsAdjutant(t, env, tc.args...)
		if code != tc.code || !strings.Contains(out+errOut, tc.want) {
			t.Errorf("%q: code %d, want %d and %q in:\n%s%s", tc.args, code, tc.code, tc.want, out, errOut)
		}
	}
}

var (
	codeSpan      = regexp.MustCompile("(?s)```.*?```|`[^`\n]+`")
	adjutantCall  = regexp.MustCompile(`\badjutant((?:[ \t]+[^\s` + "`" + `;&|#']+)+)`)
	bareFlag      = regexp.MustCompile("^`(--?[a-z][a-z-]*)")
	plainWord     = regexp.MustCompile(`^[a-z]+$`)
	websearchCall = regexp.MustCompile(`(?m)(?:^|[\s` + "`" + `(])websearch((?:[ \t]+[^\s` + "`" + `;&|#']+)*)`)
)

// TestSkillsNameRealCommands checks every subcommand and flag of adjutant in
// the skills against the help of this binary.
func TestSkillsNameRealCommands(t *testing.T) {
	helps := map[string]string{}
	help := func(sub string) string {
		if _, ok := helps[sub]; !ok {
			args := []string{sub, "--help"}
			if sub == "" || sub == "version" { // version has no help of its own
				args = []string{"--help"}
			}
			code, out, errOut := runAsAdjutant(t, nil, args...)
			if code != 0 {
				t.Errorf("adjutant %s: code %d", strings.Join(args, " "), code)
			}
			helps[sub] = out + errOut
		}
		return helps[sub]
	}
	// The flag package prints long flags with one dash.
	hasFlag := func(text, flag string) bool {
		return regexp.MustCompile(`(?m)(^|[\s(\[])--?` + regexp.QuoteMeta(strings.TrimLeft(flag, "-")) + `($|[^\w-])`).MatchString(text)
	}
	calls := 0
	for _, name := range skillNames(t) {
		_, text, _ := runAsAdjutant(t, nil, "skills", "show", name)
		var bare []string
		for _, span := range codeSpan.FindAllString(text, -1) {
			if m := bareFlag.FindStringSubmatch(span); m != nil {
				bare = append(bare, m[1])
			}
			for _, m := range adjutantCall.FindAllStringSubmatch(span, -1) {
				calls++
				words := strings.Fields(m[1])
				sub := words[0]
				if !plainWord.MatchString(sub) || !strings.Contains(help(""), "adjutant "+sub) {
					t.Errorf("%s: adjutant has no subcommand %q (%s)", name, sub, m[0])
					continue
				}
				for i, word := range words[1:] {
					if word == "--" {
						break
					}
					switch {
					case strings.HasPrefix(word, "-"):
						if !hasFlag(help(sub), word) {
							t.Errorf("%s: adjutant %s has no flag %s", name, sub, word)
						}
					case i == 0 && plainWord.MatchString(word):
						if !strings.Contains(help(sub), "adjutant "+sub+" "+word) {
							t.Errorf("%s: adjutant %s has no subcommand %s", name, sub, word)
						}
					}
				}
			}
		}
		// websearch is its own command; its flags are those of adjutant websearch.
		for _, span := range codeSpan.FindAllString(text, -1) {
			for _, m := range websearchCall.FindAllStringSubmatch(span, -1) {
				for _, word := range strings.Fields(m[1]) {
					if word == "--" {
						break
					}
					if strings.HasPrefix(word, "-") && !hasFlag(help("websearch"), word) {
						t.Errorf("%s: websearch has no flag %s", name, word)
					}
				}
			}
		}
		// A flag on its own, as in a table, belongs to any of the commands.
		for _, flag := range bare {
			if !slices.ContainsFunc([]string{"drain", "cron", "check", "bg", "websearch"}, func(sub string) bool { return hasFlag(help(sub), flag) }) && !slices.Contains(otherFlags, flag) {
				t.Errorf("%s: no adjutant command has the flag %s", name, flag)
			}
		}
	}
	if calls < 20 {
		t.Errorf("found only %d calls of adjutant in the skills", calls)
	}
}

// otherFlags are flags of other programs that a skill names on their own.
var otherFlags = []string{"--reason", "--yes"}

// TestWebsearchName checks that the websearch symlink reaches websearch.
func TestWebsearchName(t *testing.T) {
	code, out, _ := runAs(t, "/usr/local/bin/websearch", []string{"HOME=" + t.TempDir()}, "--count", "0", "q")
	if code != 2 || !strings.Contains(out, `"code":"usage"`) {
		t.Errorf("code %d, stdout %s", code, out)
	}
	if code, out, _ := runAs(t, "websearch", nil, "--help"); code != 0 || !strings.HasPrefix(out, "Usage: websearch") {
		t.Errorf("--help: code %d, stdout %s", code, out)
	}
}
