// SPDX-License-Identifier: Apache-2.0

package guard

import "testing"

// IsHandIn is RunsTransition for the default template.
func IsHandIn(command string) bool { return RunsTransition(command, "trn_df_review") }

func TestRunsConfiguredTransition(t *testing.T) {
	for command, want := range map[string]bool{
		"flow items transition wi_1 --transition trn_tw_hand_in":         true,
		"flow items transition wi_1 --transition=trn_tw_hand_in":         true,
		"true && flow items transition --transition trn_tw_hand_in wi_1": true,
		"flow items transition wi_1 --transition trn_df_review":          false,
		"flow items transition wi_1 --transition trn_tw_hand_in_later":   false,
		`echo "flow items transition wi_1 --transition trn_tw_hand_in"`:  false,
	} {
		if got := RunsTransition(command, "trn_tw_hand_in"); got != want {
			t.Errorf("RunsTransition(%q) = %v", command, got)
		}
	}
}
