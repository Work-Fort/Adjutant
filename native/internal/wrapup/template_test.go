// SPDX-License-Identifier: Apache-2.0

package wrapup

import (
	"strings"
	"testing"
	"time"
)

func TestTextsWithoutGit(t *testing.T) {
	w := NewWarner(time.Now().Add(-9*time.Minute), 10*time.Minute)
	w.NoGit = true
	got := w.Take()
	if want := "About 1 minute left before this worker is stopped. Deliver your work now, the way the work item says: everything left in this VM is lost. Hand in only if the work is done. " + FinishBy(w.Deadline()); got != want {
		t.Errorf("warning %q, want %q", got, want)
	}
	for _, text := range []string{got, PromptNoGit, DeadlineNote(w.Deadline())} {
		for _, bad := range []string{"ommit", "push", "branch"} {
			if strings.Contains(text, bad) {
				t.Errorf("%q has %q", text, bad)
			}
		}
	}
}
