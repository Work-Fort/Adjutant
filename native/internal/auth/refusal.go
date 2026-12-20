// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// refusalFile marks that Hive may show an account as failed because of its
// folder. It is there before the report is sent and goes when Hive has taken a
// later one, so that the failure does not outlive its cause after a restart.
const refusalFile = "folder-refused.json"

// folderTakenReason tells the user why an account is not served. It is shown
// in the UI: no path and no content of the folder.
func folderTakenReason(ref string) string {
	return fmt.Sprintf("The name %q is already used by another sign-in on this installation. Remove this account and add it again with another name.", ref)
}

// refusalReport is the report of an account whose folder is refused. The
// account's own goroutine sends it, like all its reports: a slow one delays no
// other account, and none can overtake a later report.
type refusalReport struct {
	reason  string // "" = not refused
	sent    bool   // Hive has it
	next    time.Time
	backoff time.Duration
}

// reportRefusal tells Hive once why the account is not served, and repeats
// that only if it fails. An empty reason ends the refusal.
func (k *Keeper) reportRefusal(ctx context.Context, reason string) {
	p := &k.refusal
	if p.reason != reason {
		*p = refusalReport{reason: reason}
	}
	now := k.now()
	if reason == "" || p.sent || now.Before(p.next) || ctx.Err() != nil {
		return
	}
	if !k.refusalShown {
		if err := saveJSON(k.path(refusalFile), struct {
			Reason string `json:"reason"`
		}{reason}); err != nil {
			k.logOnce("refusal", "cannot note the report of the refused folder: %v", err)
		}
		// Even a report that fails may have reached Hive.
		k.refusalShown = true
	}
	hctx, cancel := context.WithTimeout(ctx, k.cfg.RefreshTimeout)
	err := k.cfg.Hive.PutState(hctx, hive.SignInState{State: hive.SignInFailed, Reason: reason})
	cancel()
	if err == nil {
		p.sent = true
		return
	}
	if ctx.Err() != nil {
		return
	}
	if p.backoff == 0 {
		k.logf("cannot report the refused folder to Hive (retrying): %v", err)
	}
	p.backoff = min(max(2*p.backoff, minRefreshBackoff), maxRefreshBackoff)
	p.next = k.now().Add(p.backoff)
}

// loadRefusal reads the mark of an earlier run.
func (k *Keeper) loadRefusal() {
	_, err := os.Lstat(k.path(refusalFile))
	k.refusalShown = err == nil
}

// refusalReplaced notes that Hive does not show the refused folder any more.
func (k *Keeper) refusalReplaced() {
	if !k.refusalShown {
		return
	}
	k.refusalShown = false
	if _, err := removeFile(k.path(refusalFile)); err != nil {
		k.logf("cannot remove the note of the refused folder: %v", err)
	}
}
