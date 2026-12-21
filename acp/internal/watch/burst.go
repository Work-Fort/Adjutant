// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Request JSON so the press can be distinguished from typed text before
// saving a burst. Keep Sharkfin's line layout for prompts and routing.
func formatBurst(out string) string {
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		var m Message
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		} // older line output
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
		lines[i] = fmt.Sprintf("%s %s (%s)%s: %s", ref, m.From, kind, m.press(), withAttachments(body, []byte(line)))
	}
	return strings.Join(lines, "\n")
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
