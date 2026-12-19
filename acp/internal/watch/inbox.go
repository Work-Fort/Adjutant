// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/statefile"
)

// PendingFile is the file under ADJUTANT_STATE_DIR holding messages that were
// received but not yet handed to a turn.
const PendingFile = "pending-messages.json"

// PendingSteerFile is the same for urgent messages waiting to be injected into
// the active turn.
const PendingSteerFile = "pending-steers.json"

// PendingJobsFile is the same for the runner's own notices: results of
// background jobs and reminders of schedules.
const PendingJobsFile = "pending-jobs.json"

// BurstInbox buffers non-empty Sharkfin message bursts produced by the single
// background watch loop so bursts are never dropped while a turn is active.
//
// `sharkfin watch` advances its cursor before printing a message, so once a
// burst reaches the runner Sharkfin never delivers it again. An inbox opened
// with OpenBurstInbox therefore mirrors its contents to a file: a burst is
// saved as it arrives and removed from the file only by Commit, after it was
// handed to a turn. A crash between the two re-delivers rather than loses it.
type BurstInbox struct {
	mu      sync.Mutex
	offered []string // returned by Next, not yet committed
	bursts  []string
	// offeredMid and burstsMid run parallel to offered and bursts: true for a
	// burst pushed while a turn was active (see SetTurnActive).
	offeredMid []bool
	burstsMid  []bool
	turnActive bool
	notify     chan struct{}

	path  string // "" keeps the inbox in memory only
	dirty bool   // the file does not match offered+bursts
	logf  func(string, ...any)
}

type pendingFile struct {
	SavedAt time.Time `json:"saved_at"`
	Bursts  []string  `json:"bursts"`
	// MidTurn runs parallel to Bursts. Files written before it existed, or
	// with a shorter list, load the missing entries as false.
	MidTurn []bool `json:"mid_turn,omitempty"`
}

// NewBurstInbox constructs an initialized in-memory BurstInbox.
func NewBurstInbox() *BurstInbox {
	return &BurstInbox{
		notify: make(chan struct{}, 1),
		logf:   func(string, ...any) {},
	}
}

// OpenBurstInbox returns an inbox saved to path, preloaded with the bursts a
// previous run left there. An undecodable file is moved aside, not deleted.
func OpenBurstInbox(path string, logf func(string, ...any)) *BurstInbox {
	b := NewBurstInbox()
	b.path = path
	if logf != nil {
		b.logf = logf
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return b
	}
	var saved pendingFile
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		aside := fmt.Sprintf("%s.unreadable-%d", path, time.Now().UnixNano())
		b.logf("pending messages: cannot load %s, keeping it as %s: %v", path, aside, err)
		if err := os.Rename(path, aside); err != nil {
			b.logf("pending messages: %v", err)
		}
		return b
	}
	if len(saved.Bursts) > 0 {
		b.logf("pending messages: loaded %d unhandled burst(s) saved at %s", len(saved.Bursts), saved.SavedAt.Format(time.RFC3339))
		b.bursts = saved.Bursts
		b.burstsMid = make([]bool, len(saved.Bursts))
		copy(b.burstsMid, saved.MidTurn)
		b.signal()
	}
	return b
}

func (b *BurstInbox) signal() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

// SetTurnActive records whether a turn is running. Bursts pushed while it is
// are marked as having arrived mid-turn (see NextWithMeta).
func (b *BurstInbox) SetTurnActive(active bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.turnActive = active
}

// Push appends burst, saves it, and signals Notify. A failed save is logged
// and retried by the next change or Flush.
func (b *BurstInbox) Push(burst string) {
	if strings.TrimSpace(burst) == "" {
		return
	}
	b.mu.Lock()
	b.bursts = append(b.bursts, burst)
	b.burstsMid = append(b.burstsMid, b.turnActive)
	b.saveLocked()
	b.mu.Unlock()
	b.signal()
}

// Next returns all queued bursts joined by newlines, or "". They stay saved
// until Commit; Rollback queues them again.
func (b *BurstInbox) Next() string {
	out, _ := b.NextWithMeta()
	return out
}

// NextWithMeta is Next that also reports whether any of the returned bursts
// arrived while a turn was active.
func (b *BurstInbox) NextWithMeta() (burst string, midTurn bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := strings.Join(b.bursts, "\n")
	midTurn = slices.Contains(b.burstsMid, true)
	b.offered = append(b.offered, b.bursts...)
	b.offeredMid = append(b.offeredMid, b.burstsMid...)
	b.bursts, b.burstsMid = nil, nil
	return out, midTurn
}

// Pending returns all bursts not yet committed, joined by newlines, and leaves
// them where they are.
func (b *BurstInbox) Pending() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(slices.Concat(b.offered, b.bursts), "\n")
}

// Commit drops the bursts returned by Next: they were handed to a turn.
func (b *BurstInbox) Commit() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.offered) == 0 {
		return
	}
	b.offered, b.offeredMid = nil, nil
	b.saveLocked()
}

// Rollback puts uncommitted bursts back at the front of the queue, because no
// turn received them. It does not signal Notify.
func (b *BurstInbox) Rollback() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bursts = append(b.offered, b.bursts...)
	b.burstsMid = append(b.offeredMid, b.burstsMid...)
	b.offered, b.offeredMid = nil, nil
}

// Has reports whether a burst starting with prefix still waits for delivery,
// including one returned by Next but not yet committed.
func (b *BurstInbox) Has(prefix string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	match := func(burst string) bool { return strings.HasPrefix(burst, prefix) }
	return slices.ContainsFunc(b.offered, match) || slices.ContainsFunc(b.bursts, match)
}

// Drop removes the queued bursts starting with prefix. Bursts already returned
// by Next are kept.
func (b *BurstInbox) Drop(prefix string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.bursts)
	keptBursts, keptMid := b.bursts[:0], b.burstsMid[:0]
	for i, burst := range b.bursts {
		if strings.HasPrefix(burst, prefix) {
			continue
		}
		keptBursts = append(keptBursts, burst)
		keptMid = append(keptMid, b.burstsMid[i])
	}
	clear(b.bursts[len(keptBursts):])
	b.bursts, b.burstsMid = keptBursts, keptMid
	if len(b.bursts) != n {
		b.saveLocked()
	}
}

// Drain removes and returns all queued bursts joined by newlines, or "".
func (b *BurstInbox) Drain() string {
	out := b.Next()
	b.Commit()
	return out
}

// Notify returns a channel signalled whenever Push appends a burst.
func (b *BurstInbox) Notify() <-chan struct{} {
	return b.notify
}

// Flush retries a failed save. nil means every unhandled burst is on disk.
func (b *BurstInbox) Flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.dirty {
		return nil
	}
	return b.saveLocked()
}

func (b *BurstInbox) saveLocked() error {
	if b.path == "" {
		return nil
	}
	err := b.writeLocked()
	b.dirty = err != nil
	if err != nil {
		b.logf("pending messages: save failed: %v", err)
	}
	return err
}

func (b *BurstInbox) writeLocked() error {
	all := append(append([]string{}, b.offered...), b.bursts...)
	if len(all) == 0 {
		if err := os.Remove(b.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	saved := pendingFile{SavedAt: time.Now().UTC(), Bursts: all}
	if mid := slices.Concat(b.offeredMid, b.burstsMid); slices.Contains(mid, true) {
		saved.MidTurn = mid
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	return statefile.Write(b.path, data)
}
