// SPDX-License-Identifier: Apache-2.0

package watch

import "encoding/json"

// ReadFrame decodes one /notifications/subscribe frame that was read without
// the sharkfin CLI, and renders it as a runner that uses the CLI does. ok is
// false for a frame that is not a message with a numeric ID, such as a reaction.
func ReadFrame(frame []byte) (m Message, line string, ok bool) {
	if frameType(frame) != "" || json.Unmarshal(frame, &m) != nil || m.ID <= 0 {
		return Message{}, "", false
	}
	return m, m.line(frame), true
}
