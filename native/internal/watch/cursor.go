// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// watchStateFile is the file under ADJUTANT_STATE_DIR with the cursor of the
// watch loop: the IDs of the last message and reaction it delivered.
const watchStateFile = "sharkfin-watch.state"

// watchCursor holds the highest message and reaction IDs seen; 0 = none.
type watchCursor struct {
	msgID, reactionID int64
}

// parseWatchState reads a watch state file: the message ID on the first line
// and, when reaction wakes are active, last_reaction_id=<N> on a second one.
// Anything else is malformed.
func parseWatchState(data string) (msgID, reactionID int64, ok bool) {
	first, rest, _ := strings.Cut(strings.TrimSpace(data), "\n")
	msgID, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil || msgID < 0 {
		return 0, 0, false
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		n, found := strings.CutPrefix(rest, "last_reaction_id=")
		if !found {
			return 0, 0, false
		}
		id, err := strconv.ParseUint(n, 10, 63) // accepts no sign
		if err != nil {
			return 0, 0, false
		}
		reactionID = int64(id)
	}
	return msgID, reactionID, true
}

// readWatchState reads the watch state file in stateDir. ok is false if it is
// missing, unreadable or malformed.
func readWatchState(stateDir string) (c watchCursor, ok bool) {
	data, err := os.ReadFile(filepath.Join(stateDir, watchStateFile))
	if err != nil {
		return watchCursor{}, false
	}
	c.msgID, c.reactionID, ok = parseWatchState(string(data))
	return c, ok
}

// cursorGuard remembers what the watch loop delivered and compares it with the
// state file. `sharkfin watch` exits 0 even if it cannot save its cursor (such
// as on a full disk), and would then deliver the same messages again and again.
type cursorGuard struct {
	stateDir string // "" = no state file
	stalls   *stallTracker
	logf     func(string, ...any)

	seen   watchCursor
	disk   watchCursor // as last read
	diskOK bool

	stuck    bool
	stuckMsg int64  // message ID in the file when it last failed to keep up, -1 = none
	detail   string // of the last report
}

func newCursorGuard(stateDir string, stalls *stallTracker, logf func(string, ...any)) *cursorGuard {
	g := &cursorGuard{stateDir: stateDir, stalls: stalls, logf: logf, stuckMsg: -1}
	if stateDir != "" {
		g.disk, g.diskOK = readWatchState(stateDir)
		g.seen = g.disk
	}
	return g
}

// since returns the message ID the next watch must start after because the
// state file is behind, 0 if the file is right.
func (g *cursorGuard) since() int64 {
	if g.stateDir == "" || g.diskOK && g.disk.msgID >= g.seen.msgID {
		return 0
	}
	return g.seen.msgID
}

// check rereads the state file after a watch that returned d. It reports a file
// that did not keep up as a stall, until the file catches up; recovered is true
// when that happens.
func (g *cursorGuard) check(d delivery) (recovered bool) {
	if g.stateDir == "" || !g.stuck && d.messages+d.reactions == 0 {
		return false
	}
	g.disk, g.diskOK = readWatchState(g.stateDir)
	reactionsSaved := g.disk.reactionID >= g.seen.reactionID
	if !g.diskOK || g.disk.msgID < g.seen.msgID || d.reactions > 0 && !reactionsSaved {
		g.stuck = true
		if g.diskOK {
			g.stuckMsg = g.disk.msgID
		}
		g.report()
		return false
	}
	// A reaction ID that was not saved stays behind until the next reaction.
	// That the message ID moved again shows that the file can be written.
	if !g.stuck || !reactionsSaved && g.disk.msgID <= g.stuckMsg {
		return false
	}
	g.stuck, g.stuckMsg, g.detail = false, -1, ""
	if g.logf != nil {
		g.logf("sharkfin: watch state file %s is being saved again", filepath.Join(g.stateDir, watchStateFile))
	}
	g.stalls.stateSaved()
	return true
}

// report logs and reports the stuck file, once for each change.
func (g *cursorGuard) report() {
	onDisk := "missing or unreadable"
	if g.diskOK {
		onDisk = fmt.Sprintf("at message %d, reaction %d", g.disk.msgID, g.disk.reactionID)
	}
	detail := fmt.Sprintf("sharkfin watch cannot save %s: file %s, delivered up to message %d, reaction %d; check disk space and quota of the state directory",
		filepath.Join(g.stateDir, watchStateFile), onDisk, g.seen.msgID, g.seen.reactionID)
	if detail == g.detail {
		return
	}
	g.detail = detail
	if g.logf != nil {
		g.logf("sharkfin: %s", detail)
	}
	g.stalls.stateStuck(detail)
}
