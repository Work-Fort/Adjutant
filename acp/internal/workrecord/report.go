// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"fmt"
	"strings"
)

// MaxReportBytes caps a hand-in report. Flow refuses comments (and reports)
// of more than 16 KiB.
const MaxReportBytes = 15 << 10

// maxPushFacts is how many pushes the facts of a report name at most.
const maxPushFacts = 3

// reportCut marks where a long report was cut.
const reportCut = "\n\n[... the report was cut at 15 KiB ...]"

// NoFinalReport replaces the agent's text in a report when it wrote none.
const NoFinalReport = "_No final report from the agent._"

// Report is what the runner posts on the work item at a hand-in: label (for
// example "Hand-in report" or "Timeout report"), the agent's final message,
// the same text the record prints as its final message, and a short block of
// facts (pushes, whether wip/<item> was saved). It goes through the record's
// filter and has at most MaxReportBytes. It never holds prompts, tool output
// or the agent's reasoning: only text the agent wrote as its message.
func (r *Recorder) Report(label string) (out string) {
	if r == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			out = "## " + label + "\n\n(the report could not be built)"
		}
	}()
	r.secrets.refresh(refreshWait)
	r.mu.Lock()
	text := r.reportText()
	facts := r.reportFacts()
	r.mu.Unlock()

	var b strings.Builder
	b.WriteString("## " + label + "\n\n")
	b.WriteString("**Facts (from the runner):**\n")
	for _, f := range facts {
		b.WriteString("- " + strings.ReplaceAll(f, "\n", " ") + "\n")
	}
	b.WriteString("\n**Final message of the agent:**\n\n")
	head := b.String()
	if strings.TrimSpace(text) == "" {
		return head + NoFinalReport
	}
	return CutReport(head + text)
}

// CutReport cuts s to MaxReportBytes, with a marker, on a UTF-8 boundary.
func CutReport(s string) string {
	if len(s) <= MaxReportBytes {
		return s
	}
	return strings.ToValidUTF8(s[:MaxReportBytes-len(reportCut)], "") + reportCut
}

// reportText is the agent's final message, filtered: its current message, or
// the last one it finished. Called with r.mu held.
func (r *Recorder) reportText() string {
	if r.off() {
		return ""
	}
	m := r.text
	if m.blank() {
		m = r.recent[0]
	}
	if m.blank() {
		return ""
	}
	return strings.Join(r.messageLines(m), "\n")
}

// reportFacts are the facts of a report. Called with r.mu held.
func (r *Recorder) reportFacts() []string {
	var facts []string
	switch {
	case r.off():
		facts = append(facts, "the work record is off: pushes are not known")
	case r.opts.NoGit:
	case len(r.pushFacts) > 0:
		facts = append(facts, r.pushFacts...)
	case r.pushed:
		facts = append(facts, "git push run, result not known yet")
	default:
		facts = append(facts, "No git push was run")
	}
	saved := false
	for _, n := range r.notes {
		if strings.HasPrefix(n, "wip ") {
			saved = true
		}
		facts = append(facts, n)
	}
	if !saved && !r.opts.NoGit && !r.off() {
		facts = append(facts, "wip/<item> was not saved by the runner")
	}
	if left := r.modelCount - len(r.modelEvents); left > 0 {
		facts = append(facts, fmt.Sprintf("%d earlier model event(s) left out", left))
	}
	return append(facts, r.modelEvents...)
}

// maxModelEvents is how many model events a report lists at most.
const maxModelEvents = 4

// ModelEvent keeps a line of the runner about a provider refusal or a model
// change (see package modelwatch) for the facts of the hand-in report. Only
// the last maxModelEvents are listed. It works with Options.Off too: the line
// holds only allowlisted values.
func (r *Recorder) ModelEvent(line string) {
	if r == nil {
		return
	}
	defer r.guard()
	line = cutChars(strings.ReplaceAll(line, "\n", " "), maxGitLineChars)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.modelCount++
	r.modelEvents = append(r.modelEvents, line)
	if len(r.modelEvents) > maxModelEvents {
		r.modelEvents = r.modelEvents[1:]
	}
}

// notePush keeps the description of a push for the facts of a report. Called
// with r.mu held.
func (r *Recorder) notePush(lines []string) {
	if len(lines) == 0 {
		return
	}
	r.pushFacts = append(r.pushFacts, cutChars(lines[0], maxGitLineChars))
	if len(r.pushFacts) > maxPushFacts {
		r.pushFacts = r.pushFacts[len(r.pushFacts)-maxPushFacts:]
	}
}
