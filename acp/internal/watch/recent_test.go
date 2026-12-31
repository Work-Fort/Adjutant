// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// recentFixture is a fake sharkfin that answers from files: <channel>.json for
// history, watch.json and handle.json for the two lists, and delivered.jsonl for
// replays. Like the real one, a replay returns the oldest 200 messages after
// --since, and waits if there are none.
type recentFixture struct {
	t    *testing.T
	dir  string
	opts RecentOptions
	mu   sync.Mutex
	logs []string
}

func newRecentFixture(t *testing.T) *recentFixture {
	f := &recentFixture{t: t, dir: t.TempDir()}
	f.write("sharkfin", `#!/bin/sh
cd "`+f.dir+`"
echo "$*" >> calls
case "$1 $2" in
  "watch list" | "handle list") cat "$1.json" ;;
  history*) [ ! -e "$2.hang" ] || exec sleep 30; cat "$2.json" ;;
  "watch --once")
    [ "$3 $4 $6 $8 $9" = "--no-state --since --burst --format json" ] || exit 9
    [ ! -e replay.sh ] || . ./replay.sh
    awk -F'[:,]' -v since="$5" '$2 > since && n < 200 { n++; print } END { exit n == 0 }' delivered.jsonl || exec sleep 30
    exec sleep 0.5 ;;
  *) exit 9 ;;
esac
`)
	if err := os.Chmod(filepath.Join(f.dir, "sharkfin"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("watch.json", `[{"channel":"dev","notify_level":"all"}]`)
	f.write("handle.json", `[]`)
	f.write("delivered.jsonl", "")
	f.opts = RecentOptions{
		SharkfinBin: filepath.Join(f.dir, "sharkfin"),
		StateDir:    f.dir,
		Names:       []string{"dev-lead", ""},
		MaxMessages: 20,
		MaxBytes:    4096,
		Timeout:     10 * time.Second,
		Logf: func(format string, args ...any) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.logs = append(f.logs, fmt.Sprintf(format, args...))
		},
	}
	return f
}

func (f *recentFixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *recentFixture) history(channel string, msgs ...recentMessage) {
	f.t.Helper()
	for i := range msgs {
		msgs[i].Channel = channel
		if msgs[i].Seq == 0 {
			msgs[i].Seq = msgs[i].ID
		}
		if msgs[i].SentAt == "" {
			msgs[i].SentAt = "2026-12-01T10:00:00Z"
		}
		msgs[i].FromType = cmp.Or(msgs[i].FromType, "agent")
	}
	data, err := json.Marshal(msgs)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(channel+".json", string(data))
}

// delivered sets what replays return, in order of ID.
func (f *recentFixture) delivered(msgs ...recentMessage) {
	f.t.Helper()
	var out strings.Builder
	for _, m := range msgs {
		m.ChannelType = cmp.Or(m.ChannelType, "channel")
		data, err := json.Marshal(m)
		if err != nil {
			f.t.Fatal(err)
		}
		out.Write(append(data, '\n'))
	}
	f.write("delivered.jsonl", out.String())
}

func (f *recentFixture) calls() string {
	data, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	return string(data)
}

// lines returns the message lines of the list.
func (f *recentFixture) lines(pending string) []string {
	f.t.Helper()
	r := NewRecent(f.opts)
	r.Start(context.Background())
	text := r.Text(pending)
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if lines[0] != recentHeader || lines[len(lines)-1] != recentFooter {
		f.t.Fatalf("unexpected frame:\n%s", text)
	}
	return lines[1 : len(lines)-1]
}

func (f *recentFixture) requireLines(pending string, want ...string) {
	f.t.Helper()
	got := f.lines(pending)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		f.t.Fatalf("got\n%s\nwant\n%s\nlogs %q", strings.Join(got, "\n"), strings.Join(want, "\n"), f.logs)
	}
}

func TestRecentFilterAndOrder(t *testing.T) {
	f := newRecentFixture(t)
	f.opts.Handle = "dev"
	f.write("watch.json", `[{"channel":"dev","notify_level":"all"},{"channel":"ops","notify_level":"mentions"},{"channel":"muted","notify_level":"none"}]`)
	f.write("handle.json", `[{"slug":"dev","holder":"agent-dev"},{"slug":"release","holder":"dev-lead"},{"slug":"ops","holder":"ops-lead"},{"slug":"free"}]`)
	f.history("dev",
		recentMessage{ID: 10, Seq: 1, From: "kaz", Body: "@dev-lead old\n\n  but\tgold", SentAt: "2026-11-01T10:00:00Z"},
		recentMessage{ID: 12, Seq: 2, From: "kaz", Body: "nobody in particular"},
		recentMessage{ID: 14, Seq: 3, From: "kaz", Body: "@dev-leader and @ops and @free"},
		recentMessage{ID: 16, Seq: 4, From: "dev-lead", Body: "my answer"},
		recentMessage{ID: 18, Seq: 5, From: "agent-dev", Body: ""},
		recentMessage{ID: 19, Seq: 6, From: "service-flow", FromType: "service", Body: "@dev-lead CI passed"},
	)
	f.history("ops",
		recentMessage{ID: 11, Seq: 71, From: "kaz", Body: "for @dev, please"},
		recentMessage{ID: 17, Seq: 72, From: "kaz", Body: "who does @release?"},
	)
	f.history("muted", recentMessage{ID: 13, From: "kaz", Body: "@dev-lead muted"})
	f.requireLines("",
		"#dev#1 kaz (agent) 2026-11-01T10:00:00Z: @dev-lead old but gold",
		"#ops#71 kaz (agent) 2026-12-01T10:00:00Z: for @dev, please",
		"#dev#4 dev-lead (agent) 2026-12-01T10:00:00Z: my answer",
		"#ops#72 kaz (agent) 2026-12-01T10:00:00Z: who does @release?",
		"#dev#5 agent-dev (agent) 2026-12-01T10:00:00Z: (no text)",
	)
	calls, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	if s := string(calls); strings.Contains(s, "muted") || !strings.Contains(s, "history dev --limit 200 --format json\n") {
		t.Fatalf("calls:\n%s", s)
	}
}

func TestRecentLimits(t *testing.T) {
	f := newRecentFixture(t)
	var msgs []recentMessage
	for i := int64(1); i <= 30; i++ {
		msgs = append(msgs, recentMessage{ID: i, From: "dev-lead", Body: fmt.Sprintf("%d %s", i, strings.Repeat("é€", 300))})
	}
	f.history("dev", msgs...)

	got := f.lines("")
	size := len(recentHeader) + len(recentFooter) + 1
	for _, line := range got {
		size += len(line) + 1
		if _, text, _ := strings.Cut(line, "Z: "); !utf8.ValidString(line) || utf8.RuneCountInString(text) != recentTextRunes || !strings.HasSuffix(text, "…") {
			t.Fatalf("bad line %q", line)
		}
	}
	next := len(got[0]) + 1
	if size > 4096 || size+next <= 4096 || !strings.HasPrefix(got[len(got)-1], "#dev#30 ") {
		t.Fatalf("%d bytes in %d lines, last %q", size, len(got), got[len(got)-1])
	}

	f.opts.MaxBytes = 1 << 20
	if got = f.lines(""); len(got) != 20 || !strings.HasPrefix(got[0], "#dev#11 ") || !strings.HasPrefix(got[19], "#dev#30 ") {
		t.Fatalf("%d lines, first %q", len(got), got[0])
	}
	// Omitted messages do not use up the limit.
	if got = f.lines("[#dev#30] a (agent): x\n[#dev/29] a (agent): y"); len(got) != 20 || !strings.HasPrefix(got[19], "#dev#28 ") {
		t.Fatalf("%d lines, last %q", len(got), got[len(got)-1])
	}
	f.opts.MaxBytes = 100
	f.requireLines("")
}

func TestRecentLeavesOutPendingMessages(t *testing.T) {
	f := newRecentFixture(t)
	f.history("dev",
		recentMessage{ID: 101, Seq: 1, From: "kaz", Body: "@dev-lead handled"},
		recentMessage{ID: 102, Seq: 2, From: "kaz", Body: "@dev-lead saved"},
		recentMessage{ID: 103, Seq: 3, From: "kaz", Body: "@dev-lead not delivered yet"},
		recentMessage{ID: 104, Seq: 4, From: "dev-lead", Body: "never delivered"},
	)
	f.write(watchStateFile, "102\n")
	// Only the reference of a message counts, not one in its text.
	f.requireLines("[#dev#2] kaz (user): @dev-lead saved, see [#dev#1] ",
		"#dev#1 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead handled",
		"#dev#4 dev-lead (agent) 2026-12-01T10:00:00Z: never delivered",
	)
	if got := readCursorFile(t, f.dir); got != "102\n" {
		t.Fatalf("cursor moved to %q", got)
	}
	// Without a cursor the watch loop starts at the present.
	if err := os.Remove(filepath.Join(f.dir, watchStateFile)); err != nil {
		t.Fatal(err)
	}
	if got := f.lines(""); len(got) != 4 {
		t.Fatalf("got %q", got)
	}
}

func readCursorFile(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, watchStateFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRecentUnwatchedChannelsAndDMs(t *testing.T) {
	f := newRecentFixture(t)
	f.write("watch.json", `[{"channel":"dev","notify_level":"all"},{"channel":"muted","notify_level":"none"}]`)
	f.history("dev", recentMessage{ID: 301, Seq: 1, From: "kaz", Body: "@dev-lead watched"})
	f.history("infra",
		recentMessage{ID: 302, Seq: 5, From: "kaz", Body: "@dev-lead unwatched"},
		recentMessage{ID: 303, Seq: 6, From: "kaz", Body: "for somebody else"},
		recentMessage{ID: 304, Seq: 7, From: "dev-lead", Body: "my answer"},
		recentMessage{ID: 305, Seq: 8, From: "ci", FromType: "service", Body: "@dev-lead passed"},
		recentMessage{ID: 320, Seq: 9, From: "kaz", Body: "@dev-lead not delivered yet"},
	)
	f.history("dm-kaz",
		recentMessage{ID: 306, Seq: 1, ChannelType: "dm", From: "kaz", Body: "no mention needed"},
		recentMessage{ID: 307, Seq: 2, ChannelType: "dm", From: "dev-lead", Body: "sure"},
		recentMessage{ID: 308, Seq: 3, ChannelType: "dm", From: "bot", FromType: "service", Body: "notice"},
		recentMessage{ID: 321, Seq: 4, ChannelType: "dm", From: "kaz", Body: "not delivered yet"},
	)
	f.delivered(
		recentMessage{ID: 301, Channel: "dev"},
		recentMessage{ID: 302, Channel: "infra"},
		recentMessage{ID: 306, Channel: "dm-kaz", ChannelType: "dm"},
		recentMessage{ID: 309, Channel: "muted"},
		recentMessage{ID: 310, Channel: "dev"},
		recentMessage{ID: 320, Channel: "infra"},
		recentMessage{ID: 322, Channel: "later"},
	)
	// The message at the cursor need not be replayed.
	for _, cursor := range []string{"310\n", "311\n"} {
		f.write(watchStateFile, cursor)
		f.requireLines("",
			"#dev#1 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead watched",
			"#infra#5 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead unwatched",
			"#infra#7 dev-lead (agent) 2026-12-01T10:00:00Z: my answer",
			"dm:dm-kaz#1 kaz (agent) 2026-12-01T10:00:00Z: no mention needed",
			"dm:dm-kaz#2 dev-lead (agent) 2026-12-01T10:00:00Z: sure",
		)
		if got := readCursorFile(t, f.dir); got != cursor {
			t.Fatalf("cursor moved to %q", got)
		}
	}
	if calls := f.calls(); strings.Contains(calls, "history muted") || strings.Contains(calls, "history later") || strings.Count(calls, "history dev ") != 2 {
		t.Fatalf("calls:\n%s", calls)
	}
	if len(f.logs) != 0 {
		t.Fatalf("logs %q", f.logs)
	}

	// Without a cursor there is no point to replay up to.
	if err := os.Remove(filepath.Join(f.dir, watchStateFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.dir, "calls")); err != nil {
		t.Fatal(err)
	}
	f.requireLines("", "#dev#1 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead watched")
	if calls := f.calls(); strings.Contains(calls, "--since") {
		t.Fatalf("calls:\n%s", calls)
	}
}

func TestRecentReplaysMoreThanOnePage(t *testing.T) {
	f := newRecentFixture(t)
	f.history("dev")
	var msgs []recentMessage
	for id := int64(1); id <= 2100; id++ {
		m := recentMessage{ID: id, Channel: "dev"}
		switch id {
		case 1000, 1001, 1500, 2000, 2001:
			m.Channel = fmt.Sprintf("c%d", id)
			f.history(m.Channel, recentMessage{ID: id, From: "kaz", Body: "@dev-lead hi"})
		}
		msgs = append(msgs, m)
	}
	f.delivered(msgs...)
	f.write(watchStateFile, "2000\n")
	f.requireLines("",
		"#c1001#1001 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead hi",
		"#c1500#1500 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead hi",
		"#c2000#2000 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead hi",
	)
	if calls := f.calls(); strings.Count(calls, "--since") != recentReplays || strings.Index(calls, "--since 1800 ") > strings.Index(calls, "--since 1000 ") {
		t.Fatalf("calls:\n%s", calls)
	}
}

func TestRecentReplayFallsBack(t *testing.T) {
	setup := func(t *testing.T, script string) *recentFixture {
		f := newRecentFixture(t)
		f.history("dev", recentMessage{ID: 1, From: "dev-lead", Body: "fine"})
		f.write(watchStateFile, "900\n")
		f.write("replay.sh", script)
		f.opts.Timeout = 3 * time.Second
		return f
	}
	const line = "#dev#1 dev-lead (agent) 2026-12-01T10:00:00Z: fine"
	for name, script := range map[string]string{
		"exit code":     `echo SECRET >&2; exit 3`,
		"bad output":    `echo SECRET; exec sleep 30`,
		"no connection": `echo "sharkfin watch: dial SECRET; retrying in 1s" >&2; exec sleep 30`,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, script)
			f.requireLines("", line)
			if len(f.logs) != 1 || !strings.Contains(f.logs[0], "may lack direct messages") || strings.Contains(f.logs[0], "SECRET") {
				t.Fatalf("logs %q", f.logs)
			}
		})
	}
	t.Run("nothing to replay", func(t *testing.T) {
		f := setup(t, "")
		started := time.Now()
		f.requireLines("", line)
		// The replays may use half of the time, and half a second to stop.
		if d := time.Since(started); d > 2500*time.Millisecond {
			t.Fatalf("took %s", d)
		}
		if len(f.logs) != 0 {
			t.Fatalf("logs %q", f.logs)
		}
	})
	t.Run("newest range is empty", func(t *testing.T) {
		f := setup(t, "")
		f.history("infra", recentMessage{ID: 650, From: "kaz", Body: "@dev-lead hi"})
		f.delivered(recentMessage{ID: 650, Channel: "infra"})
		f.requireLines("", line, "#infra#650 kaz (agent) 2026-12-01T10:00:00Z: @dev-lead hi")
	})
}

func TestRecentFailures(t *testing.T) {
	const line = "#dev#1 dev-lead (agent) 2026-12-01T10:00:00Z: fine"
	setup := func(t *testing.T) *recentFixture {
		f := newRecentFixture(t)
		f.write("watch.json", `[{"channel":"dev","notify_level":"all"},{"channel":"bad","notify_level":"all"}]`)
		f.history("dev", recentMessage{ID: 1, From: "dev-lead", Body: "fine"})
		f.history("bad", recentMessage{ID: 2, From: "dev-lead", Body: "fine"})
		return f
	}
	requireLog := func(t *testing.T, f *recentFixture, want string) {
		t.Helper()
		if len(f.logs) != 1 || !strings.Contains(f.logs[0], want) || strings.Contains(f.logs[0], "SECRET") {
			t.Fatalf("logs %q, want one with %q", f.logs, want)
		}
	}
	t.Run("one channel", func(t *testing.T) {
		f := setup(t)
		f.write("bad.json", `SECRET`)
		f.requireLines("", line)
		requireLog(t, f, "lacks 1 channel(s)")
	})
	t.Run("timeout", func(t *testing.T) {
		f := setup(t)
		f.write("bad.hang", "")
		f.opts.Timeout = time.Second
		started := time.Now()
		f.requireLines("", line)
		if d := time.Since(started); d > 5*time.Second {
			t.Fatalf("took %s", d)
		}
		requireLog(t, f, "deadline exceeded")
	})
	t.Run("no watch list", func(t *testing.T) {
		f := setup(t)
		f.write("watch.json", `{"error":"SECRET"}`)
		f.requireLines("")
		requireLog(t, f, "no list of recent messages")
	})
	t.Run("no handles", func(t *testing.T) {
		f := setup(t)
		f.write("handle.json", "")
		if got := f.lines(""); len(got) != 2 {
			t.Fatalf("got %q", got)
		}
		requireLog(t, f, "cannot look up role handles")
	})
	t.Run("no CLI", func(t *testing.T) {
		f := setup(t)
		f.opts.SharkfinBin = filepath.Join(f.dir, "missing")
		f.requireLines("")
	})
}

func TestRecentSwitchedOff(t *testing.T) {
	for _, change := range []func(*RecentOptions){
		func(o *RecentOptions) { o.MaxMessages = 0 },
		func(o *RecentOptions) { o.MaxBytes = 0 },
	} {
		f := newRecentFixture(t)
		f.history("dev", recentMessage{ID: 1, From: "dev-lead", Body: "fine"})
		change(&f.opts)
		f.requireLines("")
		if _, err := os.Stat(filepath.Join(f.dir, "calls")); err == nil {
			t.Fatal("sharkfin was called")
		}
	}
}

// The session starts after the watch loop: the list goes by the cursor from
// before it, and nothing is read without Start.
func TestRecentKeepsCursorUntilStart(t *testing.T) {
	f := newRecentFixture(t)
	f.history("dev",
		recentMessage{ID: 101, Seq: 1, From: "kaz", Body: "@dev-lead handled"},
		recentMessage{ID: 102, Seq: 2, From: "kaz", Body: "@dev-lead delivered since"},
	)
	f.write(watchStateFile, "101\n")
	r := NewRecent(f.opts)
	f.write(watchStateFile, "102\n")
	if got := r.Text(""); got != "" || f.calls() != "" {
		t.Fatalf("before Start: %q, calls %q", got, f.calls())
	}
	r.Start(context.Background())
	r.Start(context.Background())
	if got := r.Text(""); !strings.Contains(got, "#dev#1 ") || strings.Contains(got, "#dev#2 ") {
		t.Fatalf("got %q", got)
	}
	if n := strings.Count(f.calls(), "history dev "); n != 1 {
		t.Fatalf("read %d times", n)
	}
	(*Recent)(nil).Start(context.Background())
}

func TestRecentReplayIgnoresReactionFrames(t *testing.T) {
	f := newRecentFixture(t)
	f.write("replay.sh", `echo '{"type":"reaction","reaction_id":9,"target_id":501,"target_seq":42,"emoji":"👍","from":"kaz","from_type":"user","channel":"dev"}'
echo '{"type":"reaction_cursor","reaction_id":9}'
`)
	f.delivered(recentMessage{ID: 5, Channel: "dev"}, recentMessage{ID: 7, Channel: "dev"})
	r := &Recent{opts: f.opts}
	msgs, err := r.replayRange(context.Background(), 0, 7)
	if err != nil {
		t.Fatalf("replayRange: %v", err)
	}
	if len(msgs) != 2 || msgs[0].ID != 5 || msgs[1].ID != 7 {
		t.Fatalf("msgs %+v", msgs)
	}
}

func TestParseCursor(t *testing.T) {
	for data, want := range map[string]int64{
		"12345":                           12345,
		"12345\n":                         12345,
		" 7 \n":                           7,
		"12345\nlast_reaction_id=9\n":     12345,
		"12345\r\nlast_reaction_id=9\r\n": 12345,
		"0\nlast_reaction_id=0":           0,
	} {
		if got, ok := parseCursor(data); !ok || got != want {
			t.Errorf("parseCursor(%q) = %d, %v; want %d, true", data, got, ok, want)
		}
	}
	for _, data := range []string{
		"", "x", "-1", "12345\nother=9", "12345\nlast_reaction_id=",
		"12345\nlast_reaction_id=x", "12345\nlast_reaction_id=-1",
		"12345\nlast_reaction_id=9\nextra", "last_reaction_id=9",
	} {
		if got, ok := parseCursor(data); ok {
			t.Errorf("parseCursor(%q) = %d, true; want false", data, got)
		}
	}
}

func TestReadCursorTwoLineState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, watchStateFile), []byte("12345\nlast_reaction_id=9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := readCursor(dir); !ok || got != 12345 {
		t.Fatalf("readCursor = %d, %v; want 12345, true", got, ok)
	}
}
