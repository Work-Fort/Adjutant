// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const prefix = "adjutant-test: worker: record: "

// syncBuffer is a log that can be read while it is written.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newTest(t *testing.T, opts Options) (*Recorder, *syncBuffer) {
	t.Helper()
	var buf syncBuffer
	log.SetOutput(&buf)
	log.SetFlags(log.LstdFlags | log.LUTC)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	opts.Prefix = prefix
	return New(opts), &buf
}

// texts returns the printed lines without time and prefix.
func texts(t *testing.T, out string) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if l == "" {
			continue
		}
		_, text, ok := strings.Cut(l, prefix)
		if !ok {
			t.Fatalf("line without the prefix: %q", l)
		}
		lines = append(lines, text)
	}
	return lines
}

func exit(n int) *int { return &n }

func run(r *Recorder, id, command string, code int, output string) {
	r.Command(id, command)
	r.CommandEnded(id, Result{Exit: exit(code), Output: output})
}

func has(lines []string, want string) bool {
	for _, l := range lines {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func TestFinalMessage(t *testing.T) {
	const lastText = "last text the agent wrote:"
	for name, tc := range map[string]struct {
		events func(r *Recorder)
		want   []string
	}{
		"after the last tool call": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("first")
			r.ToolCalled()
			r.Text("All ")
			r.Text("done.\n\n\nBye.")
			r.TurnEnded(true)
		}, []string{"final message:", "| All done.", "| ", "| Bye."}},
		"cut off in a tool call": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("Handing in.")
			r.ToolCalled()
			r.ToolCalled()
		}, []string{lastText, "| Handing in."}},
		"report followed by short tool notes": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("Fixed selection. ")
			r.Text("Tests passed. Nothing open.")
			r.ToolCalled()
			r.Text("Pushed.")
			r.ToolCalled()
			r.Text("Done.")
			r.ToolCalled()
		}, []string{lastText, "| Done.", "longest recent text the agent wrote:", "| Fixed selection. Tests passed. Nothing open."}},
		"cut off while writing": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("old")
			r.ToolCalled()
			r.Text("I am abo")
		}, []string{lastText, "| I am abo"}},
		"failed turn": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("half")
			r.TurnEnded(false)
		}, []string{lastText, "| half"}},
		"silent turn after a reminder": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("kept")
			r.TurnEnded(true)
			r.TurnStarted()
			r.ToolCalled()
			r.TurnEnded(true)
		}, []string{lastText, "| kept"}},
		"turn the agent started itself": {func(r *Recorder) {
			r.TurnStarted()
			r.Text("waiting")
			r.TurnEnded(true)
			r.Text("tests passed")
			r.TurnEnded(true)
		}, []string{"final message:", "| tests passed"}},
		"no text": {func(r *Recorder) { r.TurnStarted() }, []string{"no final message: the agent wrote no text"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, out := newTest(t, Options{})
			tc.events(r)
			r.Finish()
			r.Finish()
			want := append([]string{StartLine, "No git push was run"}, append(tc.want, EndLine)...)
			if got := texts(t, out.String()); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

const (
	acceptedOutput = "To https://git.example/x.git\n   1111111..2222222  feat/a -> feat/a\n"
	combineOutput  = "remote: 2026/12/16 08:00:00 goose: no migrations to run. current version: 20261210000000\nremote: \nremote: Create a pull request for 'fix/a':\nremote:   https://git.example/x/pulls/new/fix/a\nremote: \nTo https://git.example/x.git\n   1111111..0610a51  fix/a -> fix/a\nbranch 'fix/a' set up to track 'origin/fix/a'.\n"
	refusedOutput  = "To https://git.example/x.git\n ! [rejected]        feat/a -> feat/a (fetch first)\nerror: failed to push some refs to 'https://git.example/x.git'\nhint: Updates were rejected\n"
)

func TestPushes(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		code    int
		output  string
		want    []string
	}{
		"accepted": {"git push origin feat/a", 0, acceptedOutput,
			[]string{"git push accepted: branch feat/a, commit 2222222"}},
		"trimmed output": {"git push 2>&1 | tail -1", 0, "1111111..2222222  feat/a -> feat/a",
			[]string{"git push accepted: branch feat/a, commit 2222222"}},
		"in a code block, with carriage returns": {"git push", 0, "```console\nWriting objects: 50%\rWriting objects: 100%\r\nTo x\r\n   1111111..2222222  HEAD -> feat/a\r\n```",
			[]string{"git push accepted: branch feat/a, commit 2222222"}},
		"forced": {"git push -f", 0, "To x\n + 1111111...2222222 feat/a -> feat/a (forced update)\n",
			[]string{"git push accepted: branch feat/a, commit 2222222"}},
		"new branch": {"git push -u origin feat/a", 0, "remote: hello\nTo x\n * [new branch]      feat/a -> feat/a\nbranch 'feat/a' set up to track 'origin/feat/a'.\n",
			[]string{"git push accepted: branch feat/a, commit unknown"}},
		"porcelain": {"git push --porcelain", 0, "To x\n*\trefs/heads/a:refs/heads/b\t[new branch]\nDone\n",
			[]string{"git push accepted: branch a -> b, commit unknown"}},
		"deleted": {"git push origin :old", 0, "To x\n - [deleted]         old\n",
			[]string{"git push accepted: branch old, commit unknown"}},
		"up to date": {"git push origin HEAD:feat/a", 0, "Everything up-to-date\n",
			[]string{"git push accepted (nothing new): branch feat/a, commit unknown"}},
		"quiet": {"git add . && git push -q origin feat/a", 0, "",
			[]string{"git push accepted (exit code 0, no output from git): branch feat/a, commit unknown"}},
		"quiet, but the exit code is of something else": {"git push -q origin feat/a; true", 0, "",
			[]string{"git push result unknown (no answer from git in the output): branch feat/a, commit unknown"}},
		"server lines from Combine": {"git push -u origin fix/a", 0, combineOutput,
			[]string{"git push accepted: branch fix/a, commit 0610a51"}},
		"quiet, with server lines": {"git push -q origin fix/a", 0, "remote: 2026/12/16 08:00:00 goose: no migrations to run. current version: 7\nremote: \n",
			[]string{"git push accepted (exit code 0): branch fix/a, commit unknown"}},
		"server lines, exit code of something else": {"git push -q origin fix/a; true", 0, "remote: goose: no migrations to run. current version: 7\n",
			[]string{"git push result unknown (no answer from git in the output): branch fix/a, commit unknown"}},
		"server lines, failed": {"make && git push -q origin fix/a", 2, "remote: goose: no migrations to run. current version: 7\n",
			[]string{"git push result unknown (no answer from git in the output): branch fix/a, commit unknown", "git: remote: goose: no migrations to run. current version: 7", "command failed, exit code 2: make && git push -q origin fix/a"}},
		"refused": {"git push origin feat/a", 1, refusedOutput,
			[]string{"git push refused: branch feat/a, commit unknown", "git: ! [rejected] feat/a -> feat/a (fetch first)", "git: error: failed to push some refs to 'https://git.example/x.git'"}},
		"refused in a pipe that succeeds": {"git push origin nope 2>&1 | tail -5", 0, "error: src refspec nope does not match any\nerror: failed to push some refs to 'origin'\n",
			[]string{"git push refused: branch nope, commit unknown", "git: error: src refspec nope does not match any", "git: error: failed to push some refs to 'origin'"}},
		"refused by the server": {"git push", 1, "remote: \nremote: breaking change\nTo x\n ! [remote rejected] a -> a (pre-receive hook declined)\nerror: failed to push some refs to 'x'\n",
			[]string{"git push refused: branch a, commit unknown", "git: remote: breaking change", "git: ! [remote rejected] a -> a (pre-receive hook declined)", "git: error: failed to push some refs to 'x'"}},
		"no connection": {"git push", 128, "fatal: unable to access 'https://u:hunter2@git.example/': timed out\n",
			[]string{"git push failed or not reached: branch the current one, commit unknown", "git: fatal: unable to access 'https://[redacted]@git.example/': timed out", "command failed, exit code 128: git push"}},
		"not reached": {"make test && git push origin a", 2, "FAIL\n",
			[]string{"git push result unknown (no answer from git in the output): branch a, commit unknown", "command failed, exit code 2: make test && git push origin a"}},
		"after a fetch": {"git fetch; git push origin a", 0, "From x\n * [new branch]      z -> origin/z\nTo x\n   1111111..2222222  a -> a\n",
			[]string{"git push accepted: branch a, commit 2222222"}},
		"two": {"git push origin a; git push origin b", 1, "To x\n   1111111..2222222  a -> a\nTo x\n ! [rejected]        b -> b (fetch first)\nerror: failed to push some refs to 'x'\n",
			[]string{"git push accepted: branch a, commit 2222222", "git push refused: branch b, commit unknown", "git: ! [rejected] b -> b (fetch first)", "git: error: failed to push some refs to 'x'"}},
		"dry run": {"git push -n origin a", 0, "To x\n   1111111..2222222  a -> a\n",
			[]string{"git push accepted (only a dry run): branch a, commit 2222222"}},
		"no push": {"git commit -m 'git push later'", 0, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			r, out := newTest(t, Options{})
			run(r, "1", tc.command, tc.code, tc.output)
			got := texts(t, out.String())
			for i, l := range got {
				got[i] = strings.Join(strings.Fields(l), " ")
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			r.Finish()
			none := tc.want == nil || name == "dry run"
			if has(texts(t, out.String()), "No git push was run") != none {
				t.Errorf("wrong statement about pushes:\n%s", out)
			}
		})
	}
}

func TestFindsPushesInScripts(t *testing.T) {
	for script, want := range map[string]int{
		"git push": 1,
		"cd /w && git add -A && git commit -m \"x; git push\" && git push origin HEAD": 1,
		"git -C /w -c a=b push":                     1,
		"GIT_TRACE=1 timeout 60 git push 2>&1":      1,
		"/usr/bin/git push>log":                     1,
		"if ! git push; then git push -f; fi":       2,
		"bash -lc 'cd x; git push'":                 1,
		"out=$(git push 2>&1); echo \"$out\"":       1,
		"echo \"result: `git push`\"":               1,
		"(git push)":                                1,
		"for b in a b; do git push origin $b; done": 1,
		"git \\\n push":                             1,
		"cat <<EOF > f\ngit push\nEOF\ngit status":  0,
		"cat <<-'EOF'\n\tgit push\n\tEOF\ngit push": 1,
		"# git push\ntrue":                          0,
		"echo git push":                             0,
		"git stash push":                            0,
		"git log --grep push":                       0,
		"grep 'git push' f; echo \"git push\"":      0,
		"git push 'unterminated":                    1,
		"$(((":                                      0,
		"git commit -F - <<'X'\nfeat: a\n\ngit push\nX\ngit push origin a": 1,
	} {
		if got := len(parsePushes(script, 0)); got != want {
			t.Errorf("%q: %d pushes, want %d", script, got, want)
		}
	}
}

// The commit of a new branch is not in git's output.
func TestCommitFromRepository(t *testing.T) {
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=master"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "init", "-q", "--bare", "remote")
	git(root, "init", "-q", "work")
	work := filepath.Join(root, "work")
	git(work, "remote", "add", "origin", filepath.Join(root, "remote"))
	git(work, "commit", "-q", "--allow-empty", "-m", "a")
	git(work, "checkout", "-q", "-b", "feat/a")
	commit := git(work, "rev-parse", "--short", "HEAD")

	for _, tc := range []struct{ workspace, command, want string }{
		{work, "git push origin feat/a", commit},
		{root, "cd work && git push origin feat/a", commit},
		{root, "git -C work push origin feat/a", commit},
		{root, "cd $DIR && git push origin feat/a", "unknown"},
	} {
		output := git(work, "push", "origin", "feat/a")
		r, out := newTest(t, Options{Workspace: tc.workspace})
		// Allow for slow git startup under load; this tests ref resolution, not latency.
		r.lookupWait = 10 * time.Second
		run(r, "1", tc.command, 0, output)
		if want := "git push accepted: branch feat/a, commit " + tc.want; !strings.Contains(out.String(), want) {
			t.Errorf("%s: want %q in:\n%s", tc.command, want, out)
		}
		git(work, "push", "-q", "origin", ":feat/a")
	}
}

func TestFailedCommands(t *testing.T) {
	r, out := newTest(t, Options{})
	run(r, "1", "go test ./...\necho second line", 1, "FAIL with s3cret output")
	run(r, "2", "true", 0, "")
	r.Command("3", "make")
	r.CommandEnded("3", Result{Failed: true})
	r.Command("4", "")
	r.CommandEnded("4", Result{Failed: true, Exit: exit(9)})
	run(r, "5", strings.Repeat("ä", 500), 1, "")
	run(r, "6", "echo "+strings.Repeat("x", maxCommandBytes), 1, "")
	r.Command("7", "sleep 240; tail -3 /tmp/ci.log")
	r.CommandEnded("7", Result{Failed: true, Output: "<error>Command timed out after 2m 0s</error>"})
	r.Command("8", "sleep 600")
	r.CommandEnded("8", Result{Failed: true, Output: "partial\nCommand killed: output file exceeded 1 GB"})
	r.Command("9", "make")
	r.CommandEnded("9", Result{Failed: true, Reason: "stopped"})
	run(r, "10", "sleep 999", 124, "exit_code: 124 (timed out after 10m0s)\n")
	run(r, "11", "go test ./...", 1, "--- FAIL: TestX\n    x_test.go:9: command timed out\n")
	r.CommandEnded("never started", Result{Failed: true})
	want := []string{
		"command failed, exit code 1: go test ./...",
		"command failed, exit code unknown: make",
		"command failed, exit code 9: (command unknown)",
		"command failed, exit code 1: " + strings.Repeat("ä", 199) + "…",
		"command failed, exit code 1: (not shown: longer than 256 KiB)",
		"command failed, timed out: sleep 240; tail -3 /tmp/ci.log",
		"command failed, stopped: sleep 600",
		"command failed, stopped: make",
		"command failed, exit code 124 (timed out): sleep 999",
		"command failed, exit code 1: go test ./...",
	}
	if got := texts(t, out.String()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

func TestRunningPushAtTheEnd(t *testing.T) {
	r, out := newTest(t, Options{})
	r.Command("1", "git push origin feat/a")
	r.Command("2", "sleep 100")
	r.Finish()
	r.CommandEnded("1", Result{Exit: exit(0), Output: acceptedOutput})
	run(r, "3", "false", 1, "")
	got := texts(t, out.String())
	if got[0] != "git push, result unknown (it had not ended): branch feat/a, commit unknown" || got[1] != StartLine || got[len(got)-1] != EndLine || has(got, "No git push") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

func TestLimits(t *testing.T) {
	long := strings.Repeat("word ", 60)
	for name, message := range map[string]string{
		"short lines":   strings.Repeat("a line\n", 2000),
		"long line":     strings.Repeat("ünïcode ", 4000),
		"mixed":         strings.Repeat(long+"\n\nshort\n", 300),
		"beyond memory": "START\n" + strings.Repeat(long+"\n", 4000) + "THE END",
	} {
		for _, commands := range []int{0, 3, 120} {
			t.Run(fmt.Sprint(name, " after ", commands, " commands"), func(t *testing.T) {
				r, out := newTest(t, Options{})
				r.TurnStarted()
				for i := range commands {
					run(r, "x", fmt.Sprintf("cmd-%d %s", i, long[:i%200]), 1, "")
				}
				live := len(out.String())
				r.Text(message)
				r.TurnEnded(true)
				r.Finish()
				got := texts(t, out.String())
				if live > maxLiveBytes || len(out.String()) > maxBytes || len(got) > maxLines {
					t.Fatalf("%d bytes live, %d in total, %d lines", live, len(out.String()), len(got))
				}
				size := 0
				for _, l := range got {
					if text, ok := strings.CutPrefix(l, "| "); ok {
						size += len(text) + 1
					}
				}
				if size > maxMessageBytes || commands == 0 && size < 600 {
					t.Errorf("%d bytes of the message", size)
				}
				if !has(got, "bytes left out") {
					t.Error("the cut is not marked")
				}
				if commands == 120 {
					if n := strings.Count(out.String(), failedNotice); n != 1 {
						t.Errorf("%d notices", n)
					}
					if !has(got, "entries were left out") || !has(got, "cmd-119 ") {
						t.Errorf("the last entries are missing:\n%s", out)
					}
				}
				if name == "beyond memory" && (!has(got, "| START") || !has(got, "| THE END")) {
					t.Errorf("head or tail missing:\n%s", out)
				}
			})
		}
	}
}

// The push before the hand-in is what a lead looks for.
func TestPushAfterManyFailedCommands(t *testing.T) {
	long := strings.Repeat("ü", maxCommandChars)
	for name, tc := range map[string]struct{ output, want, last string }{
		"accepted": {acceptedOutput, "git push accepted: branch feat/a, commit 2222222", ""},
		"refused":  {refusedOutput, "git push refused: branch feat/a, commit unknown", "git: error: failed to push some refs"},
		"refused with long lines": {strings.Repeat("remote: "+long+"\n", 5) + refusedOutput,
			"git push refused: branch feat/a, commit unknown", "git: "},
	} {
		for _, command := range []string{"false", "cmd " + long} {
			r, out := newTest(t, Options{})
			r.TurnStarted()
			for range 200 {
				run(r, "x", command, 1, "")
			}
			before := len(out.String())
			if spare := maxLiveBytes - before; spare < pushBytes || strings.Count(out.String(), "\n") > maxLiveLines-pushLines {
				t.Fatalf("%s: failed commands left only %d bytes", name, spare)
			}
			run(r, "y", "git push origin feat/a", 1, tc.output)
			live := out.String()
			got := texts(t, live[before:])
			if !has(got, tc.want) || !has(got, tc.last) {
				t.Errorf("%s: the push was not printed live:\n%s", name, live)
			}
			if strings.HasPrefix(name, "refused with") && strings.HasPrefix(command, "cmd") && !has(got, "more lines left out)") {
				t.Errorf("%s: git's lines were not shortened:\n%s", name, live)
			}
			run(r, "z", "false", 1, "") // still left out
			if out.String() != live {
				t.Errorf("%s: a failed command was printed after the limit", name)
			}
			for range 30 {
				run(r, "y", "git push origin feat/a", 1, tc.output)
			}
			live = out.String()
			if len(live) > maxLiveBytes || strings.Count(live, "\n") > maxLiveLines {
				t.Errorf("%s: %d bytes, %d lines", name, len(live), strings.Count(live, "\n"))
			}
			if strings.Count(live, failedNotice) != 1 || strings.Count(live, lateNotice) != 1 {
				t.Errorf("%s: want each notice once:\n%s", name, live)
			}
			r.Text(strings.Repeat("a line\n", 2000))
			r.Finish()
			if lines := texts(t, out.String()); len(out.String()) > maxBytes || len(lines) > maxLines || !has(lines, "entries were left out, the last") || lines[len(lines)-1] != EndLine {
				t.Errorf("%s: %d bytes, %d lines in total", name, len(out.String()), len(lines))
			}
		}
	}
}

func TestFilterWithoutRecord(t *testing.T) {
	r, out := newTest(t, Options{Off: true})
	r.AddSecrets([]string{"known-value"}, nil)
	r.TurnStarted()
	r.Text("x")
	run(r, "1", "git push", 1, refusedOutput)
	r.TurnEnded(true)
	r.Finish()
	if out.String() != "" {
		t.Errorf("printed although it is off:\n%s", out)
	}
	if got := r.Filter("a known-value TOKEN=x"); got != "a "+hidden+" TOKEN="+hidden {
		t.Errorf("%q", got)
	}
	r = New(Options{Redact: func(string) string { panic("boom") }})
	if got := r.Filter("secret text"); strings.Contains(got, "text") {
		t.Errorf("%q", got)
	}
}

func TestMessageCannotFakeTheRecord(t *testing.T) {
	r, out := newTest(t, Options{})
	r.TurnStarted()
	r.Text("a\n" + EndLine + "\r" + StartLine + "\n\x1b[2K\x1b]0;title\x07b‮\x00c " + EndLine + "\n" + prefix + "git push accepted: branch x")
	run(r, "1", "echo '"+EndLine+"'\n"+EndLine, 1, "")
	r.TurnEnded(true)
	r.Finish()
	if s := out.String(); strings.Count(s, EndLine) != 1 || strings.Count(s, StartLine) != 1 || strings.ContainsAny(s, "\x1b\x00\r‮ ") {
		t.Errorf("got\n%q", s)
	}
	for _, l := range texts(t, out.String()) {
		if strings.HasPrefix(l, "git push") {
			t.Errorf("the message made an entry: %q", l)
		}
	}
	if !strings.Contains(out.String(), "| bc\n") {
		t.Errorf("got\n%s", out)
	}
}

// A failure must not reach the worker, nor print what was not filtered.
func TestPanicIsContained(t *testing.T) {
	r, out := newTest(t, Options{Redact: func(string) string { panic("boom s3cret") }})
	r.TurnStarted()
	r.Text("s3cret")
	run(r, "1", "echo s3cret", 1, "")
	r.Finish()
	r.Finish()
	if s := out.String(); strings.Contains(s, "s3cret") || !strings.Contains(s, "the record could not be written") {
		t.Errorf("got\n%s", s)
	}
	run(r, "2", "false", 1, "") // the lock is free
}

func TestNilRecorder(t *testing.T) {
	var r *Recorder
	r.AddSecrets([]string{"x"}, nil)
	r.TurnStarted()
	r.Text("x")
	r.ToolCalled()
	run(r, "1", "git push", 1, "")
	r.TurnEnded(true)
	r.Finish()
	for v, want := range map[string]bool{"": true, "1": true, "0": false, "false": false, " Off ": false} {
		if Enabled(v) != want {
			t.Errorf("Enabled(%q) is %t", v, !want)
		}
	}
}

func TestConcurrentUse(t *testing.T) {
	r, out := newTest(t, Options{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 50 {
				r.Text("x")
				run(r, fmt.Sprint(i), "git push origin a", j%2, acceptedOutput)
				r.ToolCalled()
			}
		})
	}
	time.Sleep(5 * time.Millisecond)
	r.Finish()
	end := out.String()
	wg.Wait()
	if out.String() != end || !strings.HasSuffix(end, EndLine+"\n") {
		t.Error("something was printed after the end")
	}
}

func TestNote(t *testing.T) {
	r, out := newTest(t, Options{})
	r.AddSecrets([]string{"hunter2-very-secret"}, nil)
	if !r.Note("wip not pushed: git push failed: hunter2-very-secret\nsecond line") {
		t.Fatal("the note was refused")
	}
	r.Finish()
	if r.Note("late") {
		t.Error("a note after Finish was accepted")
	}
	want := []string{StartLine, "No git push was run", "wip not pushed: git push failed: [redacted] second line", "no final message: the agent wrote no text", EndLine}
	if got := texts(t, out.String()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if New(Options{Off: true}).Note("x") || (*Recorder)(nil).Note("x") {
		t.Error("a note without a record was accepted")
	}
}

func TestSecret(t *testing.T) {
	r := New(Options{Off: true})
	r.AddSecrets([]string{"hunter2-very-secret"}, nil)
	for text, want := range map[string]bool{
		"+func add(a, b int) int {\n+\treturn a + b\n+}\n": false,
		"diff --git a/x b/x\n+// tabs\tand\r\nline ends\n": false,
		"+const key = \"hunter2-very-secret\"\n":           true,
		"+API_KEY=abcdef123456\n":                          true,
		"+token: ghp_abcdefghijklmnopqrstuvwxyz\n":         true,
		"+-----BEGIN OPENSSH PRIVATE KEY-----\n+abc\n":     true,
	} {
		if got := r.Secret(text); got != want {
			t.Errorf("Secret(%q) = %v, want %v", text, got, want)
		}
	}
	if (*Recorder)(nil).Secret("API_KEY=abcdef123456") {
		t.Error("a nil Recorder found a secret")
	}
}

func TestFindsHandIns(t *testing.T) {
	for script, want := range map[string]bool{
		"flow items transition wi_1 --transition trn_df_review":                                        true,
		"flow items transition wi_1 --transition=trn_df_review":                                        true,
		"flow --transition trn_df_review items transition wi_1":                                        true,
		"/usr/local/bin/flow items transition --transition=trn_df_review wi_1":                         true,
		"git push origin feat/a && flow items transition wi_1 --transition trn_df_review":              true,
		"git push\nflow items transition wi_1 --transition trn_df_review":                              true,
		"cd /workspace; FLOW_URL=x mise exec -- flow items transition wi_1 --transition trn_df_review": true,
		"timeout 60 flow items transition wi_1 --transition trn_df_review":                             true,
		"bash -c 'flow items transition wi_1 --transition trn_df_review'":                              true,
		"eval flow items transition wi_1 --transition trn_df_review":                                   true,
		"echo $(flow items transition wi_1 --transition trn_df_review)":                                true,
		"echo 'flow items transition wi_1 --transition trn_df_review'":                                 false,
		`echo "flow items transition wi_1 --transition trn_df_review"`:                                 false,
		"# flow items transition wi_1 --transition trn_df_review\ntrue":                                false,
		"cat <<'EOF'\nflow items transition wi_1 --transition trn_df_review\nEOF":                      false,
		"grep trn_df_review notes.md":                                                                  false,
		"flow items show wi_1 | grep trn_df_review":                                                    false,
		"flow items transition wi_1 --transition trn_df_reject":                                        false,
		"git commit -m 'flow items transition wi_1 --transition trn_df_review'":                        false,
		"flowx items transition wi_1 --transition trn_df_review":                                       false,
	} {
		if got := findHandIn(script); got != want {
			t.Errorf("%q: got %v", script, got)
		}
	}
	if findHandIn("flow items transition wi_1 --transition trn_df_review " + strings.Repeat("x", maxCommandBytes)) {
		t.Error("a command beyond the limit was parsed")
	}
}

func TestHandIn(t *testing.T) {
	r, out := newTest(t, Options{})
	run(r, "1", "flow items transition wi_1 --transition trn_df_review", 0, "")
	run(r, "2", "git push origin feat/a && flow items transition wi_1 --transition=trn_df_review", 0, acceptedOutput)
	run(r, "3", "git push origin feat/a\nflow items transition wi_1 --transition trn_df_review", 0, acceptedOutput)
	r.Command("4", "flow items transition wi_1 --transition trn_df_review")
	r.CommandEnded("4", Result{})
	run(r, "5", "flow items transition wi_1 --transition trn_df_review", 1, "error: held")
	r.Command("6", "flow items transition wi_1 --transition trn_df_review")
	r.CommandEnded("6", Result{Failed: true, Reason: "stopped"})
	run(r, "7", "echo 'flow items transition wi_1 --transition trn_df_review'", 0, "")
	run(r, "8", "cat <<'EOF'\nflow items transition wi_1 --transition trn_df_review\nEOF", 1, "")
	want := []string{
		"hand-in command: flow items transition wi_1 --transition trn_df_review",
		"git push accepted: branch feat/a, commit 2222222",
		"hand-in command: git push origin feat/a && flow items transition wi_1 --transition=trn_df_review",
		"git push accepted: branch feat/a, commit 2222222",
		"hand-in command: flow items transition wi_1 --transition trn_df_review",
		"hand-in command, result unknown: flow items transition wi_1 --transition trn_df_review",
		"hand-in command failed, exit code 1: flow items transition wi_1 --transition trn_df_review",
		"hand-in command failed, stopped: flow items transition wi_1 --transition trn_df_review",
		"command failed, exit code 1: cat <<'EOF'",
	}
	if got := texts(t, out.String()); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

// Flow stops the worker as soon as the hand-in succeeds, before the command
// ends.
func TestRunningHandInAtTheEnd(t *testing.T) {
	r, out := newTest(t, Options{})
	r.Command("1", "git push origin feat/a && flow items transition wi_1 --transition trn_df_review")
	r.Command("2", "sleep 100")
	r.Finish()
	got := texts(t, out.String())
	want := []string{
		"git push, result unknown (it had not ended): branch feat/a, commit unknown",
		"hand-in command, result unknown (it had not ended): git push origin feat/a && flow items transition wi_1 --transition trn_df_review",
		StartLine,
	}
	if len(got) < len(want) || strings.Join(got[:len(want)], "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

// A held hand-in is printed even after failed commands reached their limit.
func TestHandInAfterManyFailedCommands(t *testing.T) {
	r, out := newTest(t, Options{})
	for range 200 {
		run(r, "x", "cmd "+strings.Repeat("ü", maxCommandChars), 1, "")
	}
	before := len(out.String())
	if !strings.Contains(out.String(), failedNotice) {
		t.Fatal("the limit for failed commands was not reached")
	}
	run(r, "y", "flow items transition wi_1 --transition trn_df_review", 1, "")
	run(r, "z", "flow items transition wi_1 --transition trn_df_review", 0, "")
	got := texts(t, out.String()[before:])
	want := []string{
		"hand-in command failed, exit code 1: flow items transition wi_1 --transition trn_df_review",
		"hand-in command: flow items transition wi_1 --transition trn_df_review",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

func TestHandInLineIsFiltered(t *testing.T) {
	r, out := newTest(t, Options{})
	const secret = "Zq8vN3kTr7Lp2Wx9"
	r.AddSecrets([]string{secret}, nil)
	run(r, "1", "export FLOW_TOKEN="+secret+"\nFLOW_TOKEN="+secret+" flow items transition wi_1 --transition trn_df_review", 0, "")
	r.Command("2", "flow --token "+secret+" items transition wi_1 --transition trn_df_review")
	r.Finish()
	got := texts(t, out.String())
	if strings.Contains(out.String(), secret) || !has(got, "hand-in command: ") || !has(got, "hand-in command, result unknown (it had not ended): flow ") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
	if strings.Contains(got[0], "export") {
		t.Errorf("the line of the hand-in was not chosen: %s", got[0])
	}
}

func TestRecentReportSharesLimit(t *testing.T) {
	r, out := newTest(t, Options{})
	r.TurnStarted()
	r.Text("old" + strings.Repeat("old words ", 1200))
	for range 4 {
		r.ToolCalled()
		r.Text("note")
	}
	r.ToolCalled()
	r.Text("report start" + strings.Repeat(" more text ", 800) + "report end")
	r.ToolCalled()
	r.Text("latest" + strings.Repeat(" note ", 900))
	r.ToolCalled()
	r.Finish()
	got := texts(t, out.String())
	size := 0
	for _, line := range got {
		if text, ok := strings.CutPrefix(line, "| "); ok {
			size += len(text) + 1
		}
	}
	if size > maxMessageBytes || !has(got, "| latest") || !has(got, "| report start") || !has(got, "report end") {
		t.Fatalf("unexpected record (%d bytes): %v", size, got)
	}
}
