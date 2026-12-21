// SPDX-License-Identifier: Apache-2.0

// Package retry keeps the messages of a turn that failed on an expired sign-in
// or a provider limit, and says when to try them again.
package retry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/drain"
	"github.com/Work-Fort/Adjutant/native/internal/statefile"
)

const (
	// File is the file under ADJUTANT_STATE_DIR holding the kept messages. The
	// acp and native runners use the same name and format, because a restart
	// can change the runner.
	File = "retry-messages.json"

	// FirstWait is the wait before the first retry. It doubles up to MaxWait.
	FirstWait = 30 * time.Second
	MaxWait   = 5 * time.Minute

	newerHeader = "[Newer messages, received after that turn started:]"
)

// Retryable reports whether a message that failed for this reason is kept.
func Retryable(reason drain.Reason) bool {
	return reason == drain.ReasonSignIn || reason == drain.ReasonProviderLimit
}

// Options configures a Keeper.
type Options struct {
	Path      string
	FirstWait time.Duration
	MaxWait   time.Duration
	Logf      func(string, ...any)
}

// Keeper follows messages from the moment a turn gets them until a turn that
// had them ends. After Fail it holds them for a retry. They are on disk from
// the first failure (Save or Fail) until Done, so a restart at any point in
// between, also during a retry, brings them back.
//
// It belongs to the goroutine of the turn loop. A nil Keeper does nothing, for
// Flow workers.
type Keeper struct {
	opts Options

	items  []item
	held   bool // to be sent again; otherwise a turn has the items
	reason drain.Reason
	due    time.Time
	wait   time.Duration // last wait; 0 = no failure since the last completed turn

	early    bool // an early retry is under way
	prevDue  time.Time
	prevWait time.Duration

	notified bool // the outage was announced
	onDisk   bool
	dirty    bool // the file does not match the items
}

type item struct {
	Text string `json:"text"`
	// Notice marks a notice of the runner itself. Its text can quote anything,
	// so it is never searched for channels.
	Notice bool `json:"notice,omitempty"`
	// seen means the live conversation contains the item.
	seen bool
}

type file struct {
	SavedAt  time.Time    `json:"saved_at"`
	Reason   drain.Reason `json:"reason"`
	Notified bool         `json:"notified,omitempty"`
	Messages []item       `json:"messages"`
}

// Open returns a Keeper holding the messages an earlier run left, due at once:
// the restart may have changed the account. An undecodable file is moved aside.
func Open(opts Options) *Keeper {
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	k := &Keeper{opts: opts}
	data, err := os.ReadFile(opts.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return k
	}
	var saved file
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", opts.Path, time.Now().UnixNano())
		opts.Logf("retry: cannot load %s, keeping it as %s: %v", opts.Path, aside, err)
		if err := os.Rename(opts.Path, aside); err != nil {
			opts.Logf("retry: %v", err)
		}
		return k
	}
	k.onDisk = true
	if len(saved.Messages) > 0 {
		opts.Logf("retry: loaded messages of a turn interrupted by %s, saved at %s", saved.Reason, saved.SavedAt.Format(time.RFC3339))
		k.items, k.reason, k.notified, k.held = saved.Messages, saved.Reason, saved.Notified, true
	}
	return k
}

// Held reports whether there is something to send again.
func (k *Keeper) Held() bool { return k != nil && k.held }

// Wait returns how long to wait before sending it, 0 if it is due or nothing
// is held.
func (k *Keeper) Wait() time.Duration {
	if !k.Held() {
		return 0
	}
	return max(0, time.Until(k.due))
}

// Blocked reports whether the last turn failed on the sign-in or a limit, so
// that another turn now cannot be expected to work.
func (k *Keeper) Blocked() bool { return k.Held() && k.wait > 0 }

// Saved reports whether the messages are kept already, so that a turn with
// them is a retry.
func (k *Keeper) Saved() bool { return k != nil && k.onDisk }

// Messages returns the messages, without notices, joined by newlines.
func (k *Keeper) Messages() string {
	if k == nil {
		return ""
	}
	var out []string
	for _, it := range k.items {
		if !it.Notice {
			out = append(out, it.Text)
		}
	}
	return strings.Join(out, "\n")
}

// Prompt returns the text of the retry, with newer messages (may be "") last.
// Items that the conversation contains already are not repeated.
func (k *Keeper) Prompt(newer string) string {
	var again, unseen []string
	for _, it := range k.items {
		if it.seen {
			continue
		}
		unseen = append(unseen, it.Text)
	}
	which := "Your last turn"
	switch {
	case len(unseen) == len(k.items) && len(unseen) > 0:
		which = "An earlier turn on the messages directly below"
		again, unseen = unseen, nil
	case len(k.items) > 0:
		which = "Your last turn, on messages above,"
	}
	cause := "a provider limit (rate limit, used-up quota or overload)"
	if k.reason == drain.ReasonSignIn {
		cause = "a sign-in that the provider refused, for example because it had expired"
	}
	parts := []string{"[This is a retry. " + which + " was interrupted by " + cause + ". Some steps may already be done. " +
		"Check what was done before you repeat anything, above all approvals, merges and posts, then finish the work.]"}
	parts = append(parts, again...)
	if newer != "" {
		unseen = append(unseen, newer)
	}
	if len(unseen) > 0 {
		parts = append(parts, newerHeader+"\n"+strings.Join(unseen, "\n"))
	}
	return strings.Join(parts, "\n\n")
}

// Begin records that a turn was given the held messages, if any, and newer.
func (k *Keeper) Begin(newer string) {
	if k == nil {
		return
	}
	k.held = false
	k.add(item{Text: newer})
}

// Seen records that the model answered a request with everything given to the
// turn, and with notices and steers that Begin was not told about.
func (k *Keeper) Seen(steers, notices string) {
	if k == nil || k.held { // held: this turn was about something else
		return
	}
	for i := range k.items {
		k.items[i].seen = true
	}
	k.add(item{Text: steers, seen: true}, item{Text: notices, Notice: true, seen: true})
}

func (k *Keeper) add(items ...item) {
	changed := false
	for _, it := range items {
		if strings.TrimSpace(it.Text) != "" {
			k.items = append(k.items, it)
			changed = true
		}
	}
	if changed && k.onDisk {
		_ = k.write()
	}
}

// Save writes the messages to disk, for a turn that failed for reason and is
// tried again at once.
func (k *Keeper) Save(reason drain.Reason) {
	k.reason = reason
	_ = k.write()
}

// Fail saves and holds the messages of a turn that failed for reason. The next
// wait is at least retryAfter, within MaxWait.
func (k *Keeper) Fail(reason drain.Reason, retryAfter time.Duration) {
	k.Save(reason)
	k.held = true
	k.schedule(retryAfter)
}

// Postpone puts off held messages that could not be given to a turn.
func (k *Keeper) Postpone() { k.schedule(0) }

// Hold makes the messages of an interrupted retry due at once.
func (k *Keeper) Hold() { k.held, k.due, k.early = true, time.Time{}, false }

// Reason returns why the messages are held.
func (k *Keeper) Reason() drain.Reason {
	if k == nil {
		return ""
	}
	return k.reason
}

// RetryNow makes held messages due at once, because why (for example "new
// message") suggests the turn can work now. It reports whether it did: not
// when nothing is held or it is due already. If that retry fails again,
// the next schedule keeps the wait and due time the held messages had, so an
// early retry never makes the backoff longer and cannot loop.
func (k *Keeper) RetryNow(why string) bool {
	if !k.Held() || !time.Now().Before(k.due) {
		return false
	}
	if !k.early {
		k.early, k.prevDue, k.prevWait = true, k.due, k.wait
	}
	k.due = time.Time{}
	k.opts.Logf("retry: %s; trying the interrupted turn now", why)
	return true
}

func (k *Keeper) schedule(retryAfter time.Duration) {
	if k.early {
		k.early = false
		if left := time.Until(k.prevDue); left > 0 {
			k.wait = k.prevWait
			d := min(max(left, retryAfter), k.opts.MaxWait)
			k.due = time.Now().Add(d)
			k.opts.Logf("retry: the early retry failed (%s); trying again in %s", k.reason, d)
			return
		}
	}
	if k.wait == 0 {
		k.wait = k.opts.FirstWait
	} else {
		k.wait *= 2
	}
	k.wait = min(k.wait, k.opts.MaxWait)
	d := min(max(k.wait, retryAfter), k.opts.MaxWait)
	k.due = time.Now().Add(d)
	k.opts.Logf("retry: the turn was interrupted by %s; trying again in %s", k.reason, d)
}

// Done ends the turn: its messages are not needed any more. A completed turn
// also ends the outage.
func (k *Keeper) Done(completed bool) {
	if k == nil {
		return
	}
	if completed {
		k.wait, k.due, k.notified, k.early = 0, time.Time{}, false, false
	}
	if !k.held {
		k.items = nil
		_ = k.write()
	}
}

// Notified reports whether SetNotified was called during this outage.
func (k *Keeper) Notified() bool { return k != nil && k.notified }

// SetNotified records that the outage was announced.
func (k *Keeper) SetNotified() {
	if k == nil {
		return
	}
	k.notified = true
	if k.onDisk {
		_ = k.write()
	}
}

// Flush retries a failed save. nil means that the file is up to date.
func (k *Keeper) Flush() error {
	if k == nil || !k.dirty {
		return nil
	}
	return k.write()
}

func (k *Keeper) write() error {
	var err error
	if len(k.items) == 0 {
		if err = os.Remove(k.opts.Path); errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	} else {
		var data []byte
		data, err = json.Marshal(file{SavedAt: time.Now().UTC(), Reason: k.reason, Notified: k.notified, Messages: k.items})
		if err == nil {
			err = statefile.Write(k.opts.Path, data)
		}
	}
	k.dirty = err != nil
	if err != nil {
		k.opts.Logf("retry: saving the messages failed: %v", err)
	}
	k.onDisk = len(k.items) > 0 // or will be, with the next Flush
	return err
}
