// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	recentTimeout = 5 * time.Second
	// recentScan is how many messages of each channel are searched: the most
	// that one `sharkfin history` call returns.
	recentScan = 200
	// recentParallel bounds the history calls running at the same time.
	recentParallel = 4
	// recentTextRunes is how much of a message is shown.
	recentTextRunes = 120

	recentHeader = "[Background from before you were started: recent Sharkfin messages that mention you or that you sent, oldest first. They are not new requests and may already have been handled. Only the start of each message is shown."
	recentFooter = "To read more: sharkfin history <channel> --around <N> --limit <n>, where N is the number after the channel name.]"
)

// burstRef matches the message reference at the start of a line printed by
// `sharkfin watch`.
var burstRef = regexp.MustCompile(`(?m)^\[(?:#|dm:)([^\s#/\]]+)[#/](\d+)\] `)

// RecentOptions configures StartRecent.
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
	opts RecentOptions
	done chan struct{}
	msgs []recentMessage // oldest first; valid once done is closed
}

type recentMessage struct {
	ID          int64  `json:"id"`
	Seq         int64  `json:"seq"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
	From        string `json:"from"`
	FromType    string `json:"from_type"`
	Body        string `json:"body"`
	SentAt      string `json:"sent_at"`
}

// StartRecent starts reading the messages in the background. Call it before the
// watch loop starts, which moves the cursor. It moves no cursor itself.
// Failures are logged, without message contents, and shorten the list.
func StartRecent(ctx context.Context, opts RecentOptions) *Recent {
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
	r := &Recent{opts: opts, done: make(chan struct{})}
	cursor, hasCursor := readCursor(opts.StateDir)
	go func() {
		defer close(r.done)
		ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
		r.load(ctx, cursor, hasCursor)
	}()
	return r
}

// Text waits for the list and formats it, without the messages that occur in
// pending: output of the watch loop that the agent gets as new messages. It
// returns "" if nothing is left.
func (r *Recent) Text(pending string) string {
	if r == nil {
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
	return fmt.Sprintf("%s#%d %s (%s) %s: %s", target, m.Seq, oneLine(m.From), oneLine(m.FromType), oneLine(m.SentAt), string(text))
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
	for _, w := range watched {
		if w.Level == "none" || w.Channel == "" {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			var page []recentMessage
			err := r.call(ctx, &page, "history", w.Channel, "--limit", strconv.Itoa(recentScan), "--format", "json")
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
					m.Channel = w.Channel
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
					if !slices.ContainsFunc(mentions, func(name string) bool { return hasMention(m.Body, name) }) {
						continue
					}
				}
				r.msgs = append(r.msgs, m)
			}
		})
	}
	wg.Wait()
	slices.SortFunc(r.msgs, func(a, b recentMessage) int { return cmp.Compare(a.ID, b.ID) })
	if failed > 0 {
		r.opts.Logf("sharkfin: the list of recent messages lacks %d channel(s): %v", failed, firstErr)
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
	cmd := exec.CommandContext(ctx, r.opts.SharkfinBin, args...)
	cmd.WaitDelay = 500 * time.Millisecond // a child may keep the pipe open
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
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
	data, err := os.ReadFile(filepath.Join(stateDir, watchStateFile))
	if err != nil {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return id, err == nil && id >= 0
}
