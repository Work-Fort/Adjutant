// SPDX-License-Identifier: Apache-2.0

package replay

import "slices"

// TurnInputDiff compares one request of arm C with the request at the same
// position in arm D.
type TurnInputDiff struct {
	StepIndex        int      `json:"step_index"`
	TurnIndex        int      `json:"turn_index"`
	Kind             string   `json:"kind"`
	CSystemDocRevs   []string `json:"c_system_doc_revs"`
	DSystemDocRevs   []string `json:"d_system_doc_revs"`
	CReminderDocRevs []string `json:"c_user_reminder_doc_revs"`
	DReminderDocRevs []string `json:"d_user_reminder_doc_revs"`
	SystemOnlyInC    []string `json:"system_only_in_c"`
	SystemOnlyInD    []string `json:"system_only_in_d"`
	ReminderOnlyInC  []string `json:"reminder_only_in_c"`
	ReminderOnlyInD  []string `json:"reminder_only_in_d"`
	SameSystem       bool     `json:"same_system"`
	SameHistoryCount bool     `json:"same_history_count"`
}

// InputDiff is the paired C-vs-D summary of what reached the model.
type InputDiff struct {
	ScenarioID string          `json:"scenario_id"`
	CTurns     int             `json:"c_turns"`
	DTurns     int             `json:"d_turns"`
	Turns      []TurnInputDiff `json:"turns"`
}

// DiffInputs pairs the serialized inputs of an arm C and an arm D result of
// the same scenario, request by request (up to the shorter of the two).
func DiffInputs(c, d Result) InputDiff {
	out := InputDiff{ScenarioID: c.ScenarioID, CTurns: len(c.SerializedInputs), DTurns: len(d.SerializedInputs), Turns: []TurnInputDiff{}}
	n := min(len(c.SerializedInputs), len(d.SerializedInputs))
	for i := range n {
		ci, di := c.SerializedInputs[i], d.SerializedInputs[i]
		out.Turns = append(out.Turns, TurnInputDiff{
			StepIndex: ci.StepIndex, TurnIndex: ci.TurnIndex, Kind: ci.Kind,
			CSystemDocRevs: ci.SystemDocRevs, DSystemDocRevs: di.SystemDocRevs,
			CReminderDocRevs: ci.UserReminderDocRevs, DReminderDocRevs: di.UserReminderDocRevs,
			SystemOnlyInC:    minus(ci.SystemDocRevs, di.SystemDocRevs),
			SystemOnlyInD:    minus(di.SystemDocRevs, ci.SystemDocRevs),
			ReminderOnlyInC:  minus(ci.UserReminderDocRevs, di.UserReminderDocRevs),
			ReminderOnlyInD:  minus(di.UserReminderDocRevs, ci.UserReminderDocRevs),
			SameSystem:       ci.SystemSHA256 == di.SystemSHA256,
			SameHistoryCount: ci.HistoryMessagesCount == di.HistoryMessagesCount,
		})
	}
	return out
}

func minus(a, b []string) []string {
	out := []string{}
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
