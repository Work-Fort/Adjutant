// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFollowWatch logs each call to $1.log. Each run prints the lines of
// out.<run>, then fails with err.<run> on stderr if that exists, else waits.
func fakeFollowWatch(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/usr/bin/env bash
d=` + shellQuoteTest(dir) + `
echo "$*" >> "$d/calls.log"
n=$(wc -l < "$d/calls.log")
[ -f "$d/out.$n" ] && cat "$d/out.$n"
if [ -f "$d/err.$n" ]; then cat "$d/err.$n" >&2; exit 1; fi
while :; do sleep 0.05; done
`
	bin = filepath.Join(dir, "sharkfin")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func shellQuoteTest(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func fastFollowerRetries(t *testing.T) {
	t.Helper()
	first, maxWait := followerFirstWait, followerMaxWait
	followerFirstWait, followerMaxWait = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { followerFirstWait, followerMaxWait = first, maxWait })
}

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func msgLine(id, seq int, channel, kind, from, body string) string {
	return msgLineAt(id, seq, channel, kind, from, body, time.Now().UTC().Format(time.RFC3339))
}

func msgLineAt(id, seq int, channel, kind, from, body, sentAt string) string {
	return fmt.Sprintf(`{"id":%d,"seq":%d,"channel":%q,"channel_type":%q,"from":%q,"from_type":"user","body":%q,"sent_at":%q}`+"\n", id, seq, channel, kind, from, body, sentAt)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFollowerRoutesMessages(t *testing.T) {
	bin, dir := fakeFollowWatch(t)
	writeFile(t, filepath.Join(dir, "out.1"), "not json\n"+
		msgLine(1, 1, "adjutant", "channel", "lead", "@dev take a look")+
		msgLine(2, 2, "adjutant", "channel", "lead", "@dev for wi_other")+
		msgLine(3, 3, "adjutant", "channel", "lead", "@dev for wi_mine and wi_other")+
		msgLine(4, 4, "adjutant", "channel", "lead", "@developer and @devs and x@dev")+
		msgLine(5, 5, "adjutant", "channel", "dev", "@dev my own")+
		msgLine(6, 6, "dm-x", "dm", "kaz", "hello")+
		msgLine(7, 7, "dm-x", "dm", "kaz", "about wi_other"))
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", WorkItemID: "wi_mine"})
	var got []Message
	waitFor(t, "messages", func() bool {
		msgs, _ := f.Take()
		got = append(got, msgs...)
		return len(got) >= 3
	})
	f.Stop()
	var refs []string
	for _, m := range got {
		refs = append(refs, m.Ref())
	}
	if want := "#adjutant#1 #adjutant#3 dm:dm-x#6"; strings.Join(refs, " ") != want {
		t.Fatalf("got %q, want %q", strings.Join(refs, " "), want)
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls.log")); string(calls) != "watch --no-state --format json\n" {
		t.Fatalf("unexpected calls %q", calls)
	}
}

// A certificate identity is the CN's first label, so the follower matches
// @combine-dev mentions and still skips its own messages.
func TestFollowerWithCertIdentity(t *testing.T) {
	cert := testCert(t, "combine-dev.agents.example.net")
	env := map[string]string{"SHARKFIN_CLIENT_CERT": cert, "HOME": filepath.Join(t.TempDir(), "nohome")}
	identity, _ := WorkerIdentity(func(k string) string { return env[k] }, t.TempDir())
	if identity != "combine-dev" {
		t.Fatalf("identity = %q, want combine-dev", identity)
	}
	bin, dir := fakeFollowWatch(t)
	writeFile(t, filepath.Join(dir, "out.1"),
		msgLine(1, 1, "combine", "channel", "combine-dev", "@combine-dev my own")+
			msgLine(2, 2, "combine", "channel", "lead", "@combine-dev take a look")+
			msgLine(3, 3, "combine", "channel", "lead", "@combine-dev.agents.example.net full CN"))
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: identity, WorkItemID: "wi_mine"})
	var got []Message
	waitFor(t, "messages", func() bool {
		msgs, _ := f.Take()
		got = append(got, msgs...)
		return len(got) >= 1
	})
	f.Stop()
	if len(got) == 0 || got[0].Ref() != "#combine#2" {
		var refs []string
		for _, m := range got {
			refs = append(refs, m.Ref())
		}
		t.Fatalf("got %v, want #combine#2 first and no own message", refs)
	}
	for _, m := range got {
		if m.From == "combine-dev" {
			t.Fatalf("own message %s queued", m.Ref())
		}
	}
}

func TestFollowerSkipsMessagesFromBeforeItStarted(t *testing.T) {
	bin, dir := fakeFollowWatch(t)
	now := time.Now().UTC()
	writeFile(t, filepath.Join(dir, "out.1"),
		msgLineAt(1, 1, "adjutant", "channel", "lead", "@dev OLD from yesterday", now.Add(-24*time.Hour).Format(time.RFC3339))+
			msgLineAt(2, 2, "adjutant", "channel", "lead", "@dev OLD a minute ago", now.Add(-time.Minute).Format(time.RFC3339Nano))+
			msgLineAt(3, 3, "adjutant", "channel", "lead", "@dev a little before the start", now.Add(-10*time.Second).Format(time.RFC3339))+
			msgLineAt(4, 4, "adjutant", "channel", "lead", "@dev no time", "")+
			msgLineAt(5, 5, "adjutant", "channel", "lead", "@dev unreadable time", "yesterday")+
			msgLine(6, 6, "adjutant", "channel", "lead", "@dev now"))
	var logs logLines
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", Logf: logs.logf})
	var got []Message
	waitFor(t, "messages", func() bool {
		msgs, _ := f.Take()
		got = append(got, msgs...)
		return len(got) >= 4
	})
	f.Stop()
	var refs []string
	for _, m := range got {
		refs = append(refs, m.Ref())
		if strings.Contains(m.Body, "OLD") {
			t.Errorf("old message %s was queued", m.Ref())
		}
	}
	if want := "#adjutant#3 #adjutant#4 #adjutant#5 #adjutant#6"; strings.Join(refs, " ") != want {
		t.Fatalf("got %q, want %q", strings.Join(refs, " "), want)
	}
	if !strings.Contains(logs.String(), "skipped #adjutant#1") || !strings.Contains(logs.String(), "skipped #adjutant#2") {
		t.Errorf("the skipped messages were not logged:\n%s", logs.String())
	}
}

func TestFollowerRunsWatchInDir(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sharkfin")
	writeFile(t, bin, "#!/usr/bin/env bash\npwd > "+shellQuoteTest(filepath.Join(dir, "pwd"))+"\nwhile :; do sleep 0.05; done\n")
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", Dir: work})
	waitFor(t, "the watch", func() bool { _, err := os.Stat(filepath.Join(dir, "pwd")); return err == nil })
	f.Stop()
	got, _ := os.ReadFile(filepath.Join(dir, "pwd"))
	want, _ := filepath.EvalSymlinks(work)
	if gotPath, _ := filepath.EvalSymlinks(strings.TrimSpace(string(got))); gotPath != want {
		t.Fatalf("watch ran in %q, want %q", got, want)
	}

	// A missing directory keeps the runner's own.
	f = StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", Dir: filepath.Join(work, "missing")})
	defer f.Stop()
	if f.opts.Dir != "" {
		t.Fatalf("a missing directory was kept: %q", f.opts.Dir)
	}
}

func TestFollowerRestartsAfterLastMessage(t *testing.T) {
	fastFollowerRetries(t)
	bin, dir := fakeFollowWatch(t)
	writeFile(t, filepath.Join(dir, "out.1"), msgLine(40, 1, "adjutant", "channel", "lead", "@dev one"))
	writeFile(t, filepath.Join(dir, "err.1"), "connection reset\n")
	// The restart replays message 40, which must not come twice.
	writeFile(t, filepath.Join(dir, "out.2"), msgLine(40, 1, "adjutant", "channel", "lead", "@dev one")+msgLine(41, 2, "adjutant", "channel", "lead", "@dev two"))
	var logs logLines
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", Logf: logs.logf})
	defer f.Stop()
	var got []Message
	waitFor(t, "messages", func() bool {
		msgs, _ := f.Take()
		got = append(got, msgs...)
		return len(got) >= 2
	})
	if len(got) != 2 || got[0].ID != 40 || got[1].ID != 41 {
		t.Fatalf("got %+v", got)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	if !strings.HasSuffix(string(calls), "watch --no-state --format json --since 40\n") {
		t.Fatalf("the restart did not go on after message 40: %q", calls)
	}
	if !strings.Contains(logs.String(), "connection reset") {
		t.Fatalf("the failure was not logged:\n%s", logs.String())
	}
}

func TestFollowerStopsOnForbidden(t *testing.T) {
	fastFollowerRetries(t)
	bin, dir := fakeFollowWatch(t)
	writeFile(t, filepath.Join(dir, "err.1"), `request failed (403 Forbidden): {"error": "forbidden by policy"}`+"\n")
	var logs logLines
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev", Logf: logs.logf})
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the follower did not stop")
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls.log")); strings.Count(string(calls), "\n") != 1 {
		t.Fatalf("a refused watch was tried again: %q", calls)
	}
	if !strings.Contains(logs.String(), "stopped") {
		t.Fatalf("not logged:\n%s", logs.String())
	}
}

func TestFollowerGivesUpAfterBoundedRestarts(t *testing.T) {
	fastFollowerRetries(t)
	bin, dir := fakeFollowWatch(t)
	for i := 1; i <= followerMaxRestarts+1; i++ {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("err.%d", i)), "dial tcp: connection refused\n")
	}
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev"})
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the follower did not give up")
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls.log")); strings.Count(string(calls), "\n") != followerMaxRestarts+1 {
		t.Fatalf("want %d runs, got %q", followerMaxRestarts+1, calls)
	}
}

func TestFollowerStopEndsWatch(t *testing.T) {
	bin, _ := fakeFollowWatch(t)
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: bin, Identity: "dev"})
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	f.Stop()
	if d := time.Since(start); d > watchStopGrace+time.Second {
		t.Fatalf("Stop took %s", d)
	}
}

func TestFollowerNilWithoutIdentity(t *testing.T) {
	f := StartFollower(context.Background(), FollowerOptions{SharkfinBin: "/nonexistent", Identity: " "})
	if f != nil {
		t.Fatal("want no follower")
	}
	msgs, dropped := f.Take()
	f.Stop()
	if msgs != nil || dropped != 0 || f.Identity() != "" {
		t.Fatal("a nil follower has nothing")
	}
}

func TestFollowerDropsOldestBeyondQueue(t *testing.T) {
	f := &Follower{opts: FollowerOptions{Identity: "dev", Logf: func(string, ...any) {}}}
	for i := 1; i <= followerMaxQueue+3; i++ {
		f.receive([]byte(msgLine(i, i, "c", "channel", "x", "@dev hi")))
	}
	msgs, dropped := f.Take()
	if len(msgs) != followerMaxQueue || dropped != 3 || msgs[0].ID != 4 {
		t.Fatalf("got %d messages starting at %d, %d dropped", len(msgs), msgs[0].ID, dropped)
	}
}

func TestFormatMessages(t *testing.T) {
	if got := FormatMessages("dev", nil, 0, false); got != "" {
		t.Fatalf("want nothing, got %q", got)
	}
	msgs := []Message{
		{Seq: 3, Channel: "adjutant", From: "lead", FromType: "user", Body: "@dev line one\r\nline two", SentAt: "2026-12-16T10:00:00Z"},
		{Seq: 4, Channel: "dm-x", ChannelType: "dm", From: "kaz", Body: strings.Repeat("é", followerMaxBody+5)},
	}
	got := FormatMessages("dev", msgs, 2, true)
	for _, want := range []string{
		"(@dev)", "sharkfin send <channel>", "already handed in", "2 older message(s) were dropped",
		"Message #adjutant#3 from lead (user) at 2026-12-16T10:00:00Z:\n| @dev line one\n| line two\n",
		"Message dm:dm-x#4 from kaz:\n", "… (cut;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(FormatMessages("dev", msgs, 0, false), "handed in") {
		t.Error("not handed in")
	}
}

func TestWorkerIdentityOrder(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(filepath.Join(root, "a", ".sharkfin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "a", ".sharkfin", "config.yaml"), "server: x\nidentity: from-workspace\n")
	xdg := filepath.Join(root, "xdg")
	if err := os.MkdirAll(filepath.Join(xdg, "sharkfin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(xdg, "sharkfin", "config.yaml"), "identity: 'from-user-config'\n")
	cert := testCert(t, "from-cert")

	env := map[string]string{"SHARKFIN_IDENTITY": "from-env", "SHARKFIN_CLIENT_CERT": cert, "XDG_CONFIG_HOME": xdg}
	getenv := func(k string) string { return env[k] }
	check := func(want string, dirs ...string) {
		t.Helper()
		if got, source := WorkerIdentity(getenv, dirs...); got != want || (want != "" && source == "") {
			t.Fatalf("got %q (%s), want %q", got, source, want)
		}
	}
	check("from-env", work)
	delete(env, "SHARKFIN_IDENTITY")
	check("from-workspace", work)
	check("from-cert", root)
	delete(env, "SHARKFIN_CLIENT_CERT")
	check("from-user-config", root)
	env["SHARKFIN_CLIENT_CERT"] = testCert(t, "combine-dev.agents.example.net")
	check("combine-dev", root)
	delete(env, "SHARKFIN_CLIENT_CERT")
	delete(env, "XDG_CONFIG_HOME")
	env["HOME"] = filepath.Join(root, "nohome")
	check("", root)
}
