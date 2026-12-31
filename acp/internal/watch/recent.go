// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

const (
	recentTimeout = 5 * time.Second
	// recentScan is how many messages of each channel are searched: the most
	// that one `sharkfin history` call returns.
	recentScan = 200
	// recentParallel bounds the history calls running at the same time.
	recentParallel = 4
	// recentReplays is how many replays of recentScan message IDs each are made
	// to find channels that are not in the watch list.
	recentReplays = 5
	// recentTextRunes is how much of a message is shown.
	recentTextRunes = 120

	recentHeader = "[Background from before you were started: recent Sharkfin messages that mention you or that you sent, oldest first. They are not new requests and may already have been handled. Only the start of each message is shown."
	recentFooter = "To read more: sharkfin history <channel> --around <N> --limit <n>, where N is the number after the channel name.]"
)

// burstRef matches the message reference at the start of a line printed by
// `sharkfin watch`.
var burstRef = regexp.MustCompile(`(?m)^\[(?:#|dm:)([^\s#/\]]+)[#/](\d+)\] `)

// RecentOptions configures NewRecent.
type RecentOptions struct {
	SharkfinBin string
	// StateDir holds the cursor of the watch loop.
	StateDir string
	// Names are the names the agent may have in Sharkfin. Empty ones are ignored.
	Names []string
	// Handle is a role handle the agent holds ("" = none known). Others are
	// looked up.
	Handle string
	// MaxMessages and MaxBytes limit the list; <= 0 switches it off.
	MaxMessages int
	MaxBytes    int
	Timeout     time.Duration // of all calls together (5s)
	Logf        func(string, ...any)
}

// Recent is a list of messages from before the runner started. It points a
// restarted agent to its conversations without repeating them. A nil Recent is
// an empty list.
type Recent struct {
	opts      RecentOptions
	cursor    int64 // of the watch loop before it started
	hasCursor bool
	done      chan struct{}   // nil until Start
	msgs      []recentMessage // oldest first; valid once done is closed
}

type recentMessage Message

// UnmarshalJSON reads the same formats as Message.
func (m *recentMessage) UnmarshalJSON(data []byte) error {
	return (*Message)(m).UnmarshalJSON(data)
}

// NewRecent prepares the list: it remembers the cursor and runs no command. Call
// it before the watch loop starts, which moves the cursor. The list stays empty
// until Start.
func NewRecent(opts RecentOptions) *Recent {
	if opts.MaxMessages <= 0 || opts.MaxBytes <= 0 {
		return nil
	}
	if opts.SharkfinBin == "" {
		opts.SharkfinBin = "sharkfin"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = recentTimeout
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	r := &Recent{opts: opts}
	r.cursor, r.hasCursor = readCursor(opts.StateDir)
	return r
}

// Start starts reading the messages in the background, once. It moves no cursor
// and takes no messages away from the watch loop, which may run already.
// Failures are logged, without message contents, and shorten the list. Start and
// Text must not be called at the same time.
func (r *Recent) Start(ctx context.Context) {
	if r == nil || r.done != nil {
		return
	}
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
		defer cancel()
		r.load(ctx, r.cursor, r.hasCursor)
	}()
}

// Text waits for the list and formats it, without the messages that occur in
// pending: output of the watch loop that the agent gets as new messages. It
// returns "" if nothing is left.
func (r *Recent) Text(pending string) string {
	if r == nil || r.done == nil {
		return ""
	}
	<-r.done
	skip := make(map[string]bool)
	for _, m := range burstRef.FindAllStringSubmatch(pending, -1) {
		skip[m[1]+"#"+m[2]] = true
	}
	size := len(recentHeader) + len("\n") + len(recentFooter)
	var lines []string // newest first
	for _, m := range slices.Backward(r.msgs) {
		if skip[fmt.Sprintf("%s#%d", m.Channel, m.Seq)] {
			continue
		}
		line := m.line()
		size += len(line) + len("\n")
		if len(lines) == r.opts.MaxMessages || size > r.opts.MaxBytes {
			break
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return ""
	}
	slices.Reverse(lines)
	return recentHeader + "\n" + strings.Join(lines, "\n") + "\n" + recentFooter
}

func (m recentMessage) line() string {
	target := "#" + m.Channel
	if m.ChannelType == "dm" {
		target = "dm:" + m.Channel
	}
	text := []rune(oneLine(m.Body))
	if len(text) > recentTextRunes {
		text = append(text[:recentTextRunes-1:recentTextRunes-1], '…')
	}
	if len(text) == 0 {
		text = []rune("(no text)")
	}
	return fmt.Sprintf("%s#%d %s (%s)%s %s: %s", target, m.Seq, oneLine(m.From), oneLine(m.FromType), Message(m).press(), oneLine(m.SentAt), string(text))
}

// oneLine replaces every run of whitespace and control characters by a space.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
}

func (r *Recent) load(ctx context.Context, cursor int64, hasCursor bool) {
	var (
		wg       sync.WaitGroup
		watchErr error
		own      []string
		mentions []string
		watched  []struct {
			Channel string `json:"channel"`
			Level   string `json:"notify_level"`
		}
	)
	wg.Go(func() { watchErr = r.call(ctx, &watched, "watch", "list", "--format", "json") })
	wg.Go(func() { own, mentions = r.identity(ctx) })
	wg.Wait()
	if watchErr != nil {
		r.opts.Logf("sharkfin: no list of recent messages: %v", watchErr)
		return
	}

	var (
		mu       sync.Mutex
		failed   int
		firstErr error
		slots    = make(chan struct{}, recentParallel)
	)
	read := func(channel string, dm bool) {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			var page []recentMessage
			err := r.call(ctx, &page, "history", channel, "--limit", strconv.Itoa(recentScan), "--format", "json")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				if firstErr == nil {
					firstErr = err
				}
				return
			}
			for _, m := range page {
				if m.Seq <= 0 {
					continue // cannot be referred to
				}
				if m.Channel == "" {
					m.Channel = channel
				}
				if !slices.Contains(own, m.From) {
					// Notices of CI, releases and the like mention the agent
					// often and would push conversations out of the list.
					if m.FromType == "service" {
						continue
					}
					// The watch loop delivers messages after the cursor as new
					// ones. It never delivers the agent's own.
					if hasCursor && m.ID > cursor {
						continue
					}
					if !dm && !slices.ContainsFunc(mentions, func(name string) bool { return hasMention(m.Body, name) }) {
						continue
					}
				}
				r.msgs = append(r.msgs, m)
			}
		})
	}
	known := make(map[string]bool)
	for _, w := range watched {
		known[w.Channel] = true
		if w.Level != "none" && w.Channel != "" {
			read(w.Channel, false)
		}
	}
	if hasCursor {
		// Runs next to the history calls, so waiting here costs them no time.
		found, err := r.replay(ctx, cursor)
		if err != nil {
			r.opts.Logf("sharkfin: the list of recent messages may lack direct messages and channels that are not watched: %v", err)
		}
		for _, m := range found {
			if !known[m.Channel] {
				known[m.Channel] = true
				read(m.Channel, m.ChannelType == "dm")
			}
		}
	}
	wg.Wait()
	slices.SortFunc(r.msgs, func(a, b recentMessage) int { return cmp.Compare(a.ID, b.ID) })
	if failed > 0 {
		r.opts.Logf("sharkfin: the list of recent messages lacks %d channel(s): %v", failed, firstErr)
	}
}

// replay returns messages that Sharkfin delivered up to the cursor. Unlike
// the watch list, they include direct messages and mentions in channels the
// agent does not watch. It takes at most half of the time for all calls.
//
// One replay returns the oldest 200 messages after its start. Each one
// therefore covers only 200 message IDs, which cannot hold more, and the newest
// IDs come first: if the time runs out, the oldest are missing.
func (r *Recent) replay(ctx context.Context, cursor int64) ([]recentMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout/2)
	defer cancel()
	var found []recentMessage
	for end := cursor; end > 0 && end > cursor-recentReplays*recentScan && ctx.Err() == nil; end -= recentScan {
		msgs, err := r.replayRange(ctx, max(end-recentScan, 0), end)
		found = append(found, msgs...)
		if err != nil {
			return found, err
		}
	}
	return found, nil
}

// replayRange returns the delivered messages with an ID above since, up to end.
// Having none is no error.
func (r *Recent) replayRange(ctx context.Context, since, end int64) ([]recentMessage, error) {
	// With nothing to replay, `sharkfin watch` waits for a new message.
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout/5)
	defer cancel()
	var (
		msgs   []recentMessage
		bad    bool
		stderr bytes.Buffer
	)
	cmd, err := spawn.Runner(ctx, r.opts.SharkfinBin, []string{"watch", "--once", "--no-state",
		"--since", strconv.FormatInt(since, 10), "--burst", "500ms", "--format", "json"}, spawn.Options{})
	if err != nil {
		return nil, fmt.Errorf("sharkfin watch --since: %w", err)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Stderr = &stderr
	cmd.Stdout = &lineWriter{line: func(line []byte) {
		switch frameType(line) {
		case frameReaction, frameReactionCursor:
			return // not a delivered message
		}
		var m recentMessage
		if bad || json.Unmarshal(line, &m) != nil || m.Channel == "" {
			bad = true
			cancel()
			return
		}
		if m.ID <= end {
			msgs = append(msgs, m)
		}
		if m.ID >= end {
			cancel() // complete: do not wait for the rest of the burst
		}
	}}
	err = cmd.Run()
	switch {
	case bad:
		err = errors.New("unexpected output")
	case ctx.Err() == nil:
		// The command ended by itself.
	case len(msgs) == 0 && bytes.Contains(stderr.Bytes(), []byte("; retrying in ")):
		err = errors.New("no connection")
	default:
		err = nil
	}
	if err != nil {
		return msgs, fmt.Errorf("sharkfin watch --since: %w", err)
	}
	return msgs, nil
}

// lineWriter calls line for every complete line written to it.
type lineWriter struct {
	rest []byte
	line func([]byte)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.rest = append(w.rest, p...)
	for {
		line, rest, ok := bytes.Cut(w.rest, []byte("\n"))
		if !ok {
			return len(p), nil
		}
		w.line(line)
		w.rest = rest
	}
}

// identity returns the agent's user names, and all names that mention it: these
// and its role handles.
func (r *Recent) identity(ctx context.Context) (own, mentions []string) {
	for _, name := range r.opts.Names {
		if name = strings.TrimSpace(name); name != "" {
			own = append(own, name)
		}
	}
	var list []struct {
		Slug   string `json:"slug"`
		Holder string `json:"holder"`
	}
	if err := r.call(ctx, &list, "handle", "list", "--format", "json"); err != nil {
		r.opts.Logf("sharkfin: cannot look up role handles for the list of recent messages: %v", err)
	}
	for _, h := range list {
		// The holder of a handle the runner claimed is the runner itself.
		if h.Slug == r.opts.Handle && h.Slug != "" && h.Holder != "" {
			own = append(own, h.Holder)
		}
	}
	mentions = slices.Clone(own)
	if r.opts.Handle != "" {
		mentions = append(mentions, r.opts.Handle)
	}
	for _, h := range list {
		if h.Holder != "" && slices.Contains(own, h.Holder) {
			mentions = append(mentions, h.Slug)
		}
	}
	return own, mentions
}

// call decodes the JSON output of a sharkfin command into out. Its errors never
// hold output of the command, which could contain messages.
func (r *Recent) call(ctx context.Context, out any, args ...string) error {
	cmd, err := spawn.Runner(ctx, r.opts.SharkfinBin, args, spawn.Options{})
	if err != nil {
		return fmt.Errorf("sharkfin %s %s: %w", args[0], args[1], err)
	}
	cmd.WaitDelay = 500 * time.Millisecond // a child may keep the pipe open
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err = cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && json.Unmarshal(stdout.Bytes(), out) != nil {
		err = errors.New("unexpected output")
	}
	if err != nil {
		return fmt.Errorf("sharkfin %s %s: %w", args[0], args[1], err)
	}
	return nil
}

// readCursor returns the ID of the last message `sharkfin watch` delivered.
// Without a cursor, it delivers only messages sent after it started.
func readCursor(stateDir string) (int64, bool) {
	c, ok := readWatchState(stateDir)
	return c.msgID, ok
}

// parseCursor returns the message ID in the contents of a watch state file.
func parseCursor(data string) (int64, bool) {
	id, _, ok := parseWatchState(data)
	return id, ok
}
