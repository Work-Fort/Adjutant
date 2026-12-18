// SPDX-License-Identifier: Apache-2.0

package worker

import (
	"context"
	"testing"
)

func TestHandedIn(t *testing.T) {
	for _, tc := range []struct {
		start, now string
		want       bool
	}{
		{"stp_df_in_progress", "stp_df_in_progress", false},
		{"stp_df_in_progress", "stp_df_local_review", true},
		{"stp_df_triage", "stp_df_in_progress", false},
		{"stp_custom", "stp_custom", false},
		{"stp_df_in_progress", "", false},
	} {
		if got := HandedIn(tc.start, tc.now); got != tc.want {
			t.Errorf("HandedIn(%q, %q) = %v", tc.start, tc.now, got)
		}
	}
}

func TestCurrentStepRejectsUnusableAnswers(t *testing.T) {
	for _, out := range []string{``, `{}`, `{"id":"wi_1"}`, `{"id":"wi_2","current_step_id":"stp_x"}`} {
		bin, _ := fakeFlow(t, "echo '"+out+"'", "", "")
		if step, err := CurrentStep(context.Background(), Options{FlowBin: bin, WorkItemID: "wi_1"}); err == nil {
			t.Errorf("%q gave step %q", out, step)
		}
	}
}
