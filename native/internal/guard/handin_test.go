// SPDX-License-Identifier: Apache-2.0

package guard

import "testing"

func TestIsHandIn(t *testing.T) {
	for _, cmd := range []string{
		`flow items transition wi_1 --transition trn_df_review`,
		`flow items transition --transition trn_df_review wi_1`,
		`flow items transition wi_1 --transition=trn_df_review`,
		`flow items transition wi_1 --transition "trn_df_review"`,
		`flow transition wi_1 trn_df_review`,
		`/usr/local/bin/flow items transition wi_1 --transition trn_df_review`,
		`git push origin HEAD && flow items transition wi_1 --transition trn_df_review`,
		"cd /workspace\nflow items transition wi_1 --transition trn_df_review 2>&1 | tail -3",
		`FOO=bar timeout 30 flow items transition wi_1 --transition trn_df_review`,
		`env -i flow items transition wi_1 --transition trn_df_review`,
		`out=$(flow items transition wi_1 --transition trn_df_review)`,
		`(cd /tmp; flow items transition wi_1 --transition trn_df_review)`,
		"cat <<'EOF' > notes.md\nhello\nEOF\nflow items transition wi_1 --transition trn_df_review",
	} {
		if !IsHandIn(cmd) {
			t.Errorf("IsHandIn(%q) = false, want true", cmd)
		}
	}
	for _, cmd := range []string{
		``,
		`flow items transition wi_1 --transition trn_df_start`,
		`flow items get wi_1`,
		`flow items update wi_1 --fields-patch '{"note":"trn_df_review transition"}'`,
		`echo "flow items transition wi_1 --transition trn_df_review"`,
		`echo flow items transition wi_1 --transition trn_df_review`,
		`sharkfin send adjutant 'I will run flow items transition wi_1 --transition trn_df_review next'`,
		"sharkfin send adjutant \"next: `flow items transition wi_1 --transition trn_df_review`\"",
		"cat <<'MSG' | sharkfin send adjutant\nflow items transition wi_1 --transition trn_df_review\nMSG",
		"sharkfin send adjutant <<EOF\nflow items transition wi_1 --transition trn_df_review\nEOF",
		`# flow items transition wi_1 --transition trn_df_review`,
		`git commit -m "flow items transition wi_1 --transition trn_df_review"`,
		`grep -rn trn_df_review . | grep transition`,
		`flowctl items transition wi_1 --transition trn_df_review`,
	} {
		if IsHandIn(cmd) {
			t.Errorf("IsHandIn(%q) = true, want false", cmd)
		}
	}
}
