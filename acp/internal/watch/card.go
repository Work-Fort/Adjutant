// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"strings"
)

type cardAction struct {
	MessageID int64  `json:"message_id"`
	Seq       int64  `json:"seq"`
	Revision  int64  `json:"revision"`
	Name      string `json:"name"`
	ID        int64  `json:"action_id"`
	Text      string `json:"text"`
}

// History can carry metadata as a JSON string. Read the original bytes even
// for Notification: Struct's float64 numbers can round a large action ID.
// Optional metadata must never turn a readable message into a decode error.
func readAction(data []byte) cardAction {
	var envelope struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return cardAction{}
	}
	raw := envelope.Metadata
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return cardAction{}
		}
		raw = []byte(s)
	}
	var fields map[string]json.RawMessage
	var a cardAction
	if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["a2ui_card_action"], &a) != nil ||
		a.MessageID <= 0 || a.Seq <= 0 || a.Revision <= 0 || a.ID <= 0 || strings.TrimSpace(a.Name) == "" || (a.Text != "fixed" && a.Text != "bound") {
		return cardAction{}
	}
	return a
}

// press is part of the runner's sender header, never inferred from the body.
func (m Message) press() string {
	a := m.action
	if a.ID == 0 || m.FromType != "user" || m.Channel == "" || m.Seq <= 0 {
		return ""
	}
	origin := "button text written by the card's agent"
	if a.Text == "bound" {
		origin = "text came from the form"
	}
	return fmt.Sprintf(" pressed %q on card #%s#%d (revision %d; action %d; %s; read input: sharkfin card action %d)", a.Name, oneLineText(m.Channel), a.Seq, a.Revision, a.ID, origin, a.ID)
}
