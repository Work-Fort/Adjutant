// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strings"
)

// Match the sender only at the start, never in quoted message text.
// Groups: current channel, legacy channel, sender kind, separator.
var senderHeader = regexp.MustCompile(`^(?:\[((?:#|dm:)[^\s#\]]+)#[0-9]+\]|\[id=[0-9]+\] ((?:#|dm:)[^\s#\]]+)) [^\s()]+ \((user|agent|bot)\)(: | pressed )`)

// delivery is the formatted output of one watch.
type delivery struct {
	text string
	// messages and reactions count the new ones that have an ID.
	messages, reactions int
	duplicates          int // left out of text
}

// formatBurst formats the output of `sharkfin watch --format json`.
func formatBurst(out string) string {
	return formatNew(out, nil).text
}

// Request JSON so the press can be distinguished from typed text before
// saving a burst. Keep Sharkfin's line layout for prompts and routing.
//
// If seen is not nil, formatNew leaves out messages and reactions up to seen
// and moves it to the last ones it formatted.
func formatNew(out string, seen *watchCursor) delivery {
	var d delivery
	isNew := func(id int64, last *int64, count *int) bool {
		if id <= 0 {
			return true // cannot be compared
		}
		if id <= *last {
			d.duplicates++
			return false
		}
		*last = id
		*count++
		return true
	}
	if seen == nil {
		isNew = func(int64, *int64, *int) bool { return true }
		seen = &watchCursor{}
	}
	var lines []string
	skipped := 0
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		switch frameType([]byte(line)) {
		case frameReactionCursor:
			continue // cursor bookkeeping, nothing for the agent
		case frameReaction:
			var r reaction
			if json.Unmarshal([]byte(line), &r) != nil || r.Channel == "" {
				skipped++
			} else if isNew(r.ReactionID, &seen.reactionID, &d.reactions) {
				lines = append(lines, r.line())
			}
			continue
		}
		var m Message
		if json.Unmarshal([]byte(line), &m) != nil {
			if match := senderHeader.FindStringSubmatch(line); match != nil && match[4] == ": " {
				lines = append(lines, line) // older line output, never a press
			} else {
				skipped++
			}
			continue
		}
		if !isNew(m.ID, &seen.msgID, &d.messages) {
			continue
		}
		lines = append(lines, m.line([]byte(line)))
	}
	if skipped > 0 {
		log.Printf("sharkfin watch: skipped %d unreadable frame(s)", skipped)
	}
	d.text = strings.Join(lines, "\n")
	return d
}

// line renders m, decoded from frame, like `sharkfin watch --format line`.
func (m Message) line(frame []byte) string {
	ref := "[" + m.Ref() + "]"
	if m.Seq <= 0 {
		ref = m.Ref()
		if m.ID > 0 {
			ref = fmt.Sprintf("[id=%d] %s", m.ID, ref)
		}
	}
	kind := m.FromType
	if kind == "" {
		kind = "user"
	}
	body := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(m.Body)
	return fmt.Sprintf("%s %s (%s)%s: %s", ref, m.From, kind, m.press(), withAttachments(body, frame))
}

// Preserve the attachment tags that sharkfin watch --format line prints.
func withAttachments(body string, data []byte) string {
	type attachment struct {
		ID, Filename string
		ContentType  string `json:"content_type"`
		Size         int64  `json:"size_bytes"`
	}
	type fields struct {
		Attachments []attachment `json:"attachments"`
	}
	var frame struct {
		fields
		Metadata fields `json:"metadata"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return body
	}
	atts := frame.Metadata.Attachments
	if len(atts) == 0 {
		atts = frame.Attachments
	}
	if len(atts) == 0 {
		return body
	}
	var names, tags []string
	clean := strings.NewReplacer("\r", " ", "\n", " ", "\t", " ", "[", "(", "]", ")")
	for _, a := range atts {
		names = append(names, a.Filename)
		size := fmt.Sprintf("%dB", a.Size)
		if a.Size >= 1<<20 {
			size = fmt.Sprintf("%.1fMB", float64(a.Size)/(1<<20))
		} else if a.Size >= 1024 {
			size = fmt.Sprintf("%dKB", (a.Size+512)/1024)
		}
		tags = append(tags, fmt.Sprintf("[📎 %s %s %s %s]", clean.Replace(a.Filename), clean.Replace(a.ContentType), size, clean.Replace(a.ID)))
	}
	if body != "" && body != "📎 "+strings.Join(names, ", ") {
		body += " "
	} else {
		body = ""
	}
	return body + strings.Join(tags, " ")
}
