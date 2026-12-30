// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"strings"

	sharkfinv1 "github.com/Work-Fort/Proto/gen/go/workfort/sharkfin/v1"
	"github.com/Work-Fort/Proto/wire"
)

// History can carry metadata as a JSON string. Read the original bytes even
// for Notification: Struct's float64 numbers can round a large action ID.
// Optional metadata must never turn a readable message into a decode error.
// It returns nil for anything but a complete action.
func readAction(data []byte) *sharkfinv1.A2UICardAction {
	var envelope struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return nil
	}
	raw := envelope.Metadata
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		raw = []byte(s)
	}
	var fields map[string]json.RawMessage
	a := &sharkfinv1.A2UICardAction{}
	if json.Unmarshal(raw, &fields) != nil || wire.Unmarshal(fields["a2ui_card_action"], a) != nil ||
		a.GetMessageId() <= 0 || a.GetSeq() <= 0 || a.GetRevision() == 0 || a.GetActionId() <= 0 ||
		strings.TrimSpace(a.GetName()) == "" || (a.GetText() != "fixed" && a.GetText() != "bound") {
		return nil
	}
	return a
}

// press is part of the runner's sender header, never inferred from the body.
func (m Message) press() string {
	a := m.action
	if a == nil || m.FromType != "user" || m.Channel == "" || m.Seq <= 0 {
		return ""
	}
	origin := "button text written by the card's agent"
	if a.GetText() == "bound" {
		origin = "text came from the form"
	}
	return fmt.Sprintf(" pressed %q on card #%s#%d (revision %d; action %d; %s; read input: sharkfin card action %d)", a.GetName(), oneLineText(m.Channel), a.GetSeq(), a.GetRevision(), a.GetActionId(), origin, a.GetActionId())
}
