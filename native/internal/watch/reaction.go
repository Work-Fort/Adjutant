// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"strconv"
)

// Sharkfin watch frame types that are not messages.
const (
	frameReaction       = "reaction"
	frameReactionCursor = "reaction_cursor"
)

// reaction is a `sharkfin watch --format json` reaction wake: a person
// reacted to one of the agent's messages. It has no top-level id, seq or
// body, so it must never be read as a Message.
type reaction struct {
	Type        string `json:"type"`
	ReactionID  int64  `json:"reaction_id"`
	TargetID    int64  `json:"target_id"`
	TargetSeq   int64  `json:"target_seq"`
	Emoji       string `json:"emoji"`
	From        string `json:"from"`
	FromType    string `json:"from_type"`
	Channel     string `json:"channel"`
	ChannelType string `json:"channel_type"`
}

// frameType returns the "type" of a JSON watch frame, "" for messages and
// lines that are not JSON objects.
func frameType(line []byte) string {
	var f struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &f) != nil {
		return ""
	}
	return f.Type
}

// line renders r like `sharkfin watch --format line`:
// [#channel#seq] from (kind) reacted emoji to your message. It falls back to
// the target's global ID when its seq is missing.
func (r reaction) line() string {
	ref := "#" + r.Channel
	if r.ChannelType == "dm" {
		ref = "dm:" + r.Channel
	}
	switch {
	case r.TargetSeq > 0:
		ref = "[" + ref + "#" + strconv.FormatInt(r.TargetSeq, 10) + "]"
	case r.TargetID > 0:
		ref = "[id=" + strconv.FormatInt(r.TargetID, 10) + "] " + ref
	}
	kind := r.FromType
	if kind == "" {
		kind = "user"
	}
	return ref + " " + oneLineText(r.From) + " (" + kind + ") reacted " + oneLineText(r.Emoji) + " to your message"
}
