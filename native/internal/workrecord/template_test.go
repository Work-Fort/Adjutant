// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"slices"
	"strings"
	"testing"
)

// findHandIn is runsHandIn for the default template.
func findHandIn(text string) bool { return runsHandIn(text, defaultHandIn) }

func TestRecordConfiguredHandIn(t *testing.T) {
	r, out := newTest(t, Options{HandIn: "trn_tw_hand_in", NoGit: true})
	run(r, "1", "flow items transition wi_1 --transition trn_df_review", 0, "")
	run(r, "2", "true\nbash -c 'flow items transition wi_1 --transition=trn_tw_hand_in'", 0, "")
	r.Command("3", "flow items transition wi_1 --transition trn_tw_hand_in")
	r.Finish()
	got := texts(t, out.String())
	want := []string{
		"hand-in command: bash -c 'flow items transition wi_1 --transition=trn_tw_hand_in'",
		"hand-in command, result unknown (it had not ended): flow items transition wi_1 --transition trn_tw_hand_in",
		StartLine, "no final message: the agent wrote no text", EndLine,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
