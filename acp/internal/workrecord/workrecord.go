// SPDX-License-Identifier: Apache-2.0

// Package workrecord prints a short record of what the agent of a Flow worker
// did to the log, so that a lead can see why a hand-in looks wrong: git pushes,
// hand-ins and failed commands as they happen, and the agent's final message at
// the end.
//
// The record must never harm the worker: it is bounded, does not use the
// network, and a failure in it is only logged. The methods of a nil Recorder do
// nothing.
package workrecord

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
)

// EnvName is the variable that turns the record off with "0".
const EnvName = "ADJUTANT_WORKER_RECORD"

// The first and the last line of the end part.
const (
	StartLine = "===== worker record: start ====="
	EndLine   = "===== worker record: end ====="
)

// Limits of the output. They include the log prefix of every line.
const (
	maxBytes     = 12 << 10
	maxLines     = 120
	maxLiveBytes = 7 << 10
	maxLiveLines = 60
	maxLateBytes = 1 << 10 // the left-out entries at the end
	maxLate      = 5

	// The part of the live limits that only pushes can use.
	pushBytes = 2 << 10
	pushLines = 15

	maxMessageBytes = 4 << 10 // of the final message, without prefixes
	maxCommandChars = 200
	maxNotes        = 5
	maxGitLineChars = 200
)

// Limits of what is kept in memory.
const (
	maxOpen         = 64
	maxCommandBytes = 256 << 10
	maxOutputBytes  = 64 << 10
	maxTextBytes    = 128 << 10 // of the head and of the tail of a message
)

const (
	logTimeBytes = len("2006/01/02 15:04:05 ") + 1 // and the line end
	failedNotice = "the limit for failed commands is reached; further ones are left out, the last of them follow at the end"
	lateNotice   = "the limit for entries is reached; further ones are left out, the last of them follow at the end"
)

// Enabled tells whether a value of EnvName leaves the record on.
func Enabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// Options configures a Recorder.
type Options struct {
	Prefix    string // of every line, after the time
	Workspace string // where commands run unless they say otherwise
	// HandIn is the Flow transition that hands the work item in
	// (trn_df_review if empty).
	HandIn string
	// NoGit means that the work is not delivered with git, so that no push is
	// nothing to point out.
	NoGit bool
	// Off turns the record off. Only AddSecrets and Filter still work.
	Off bool
	// Redact, if set, is applied in addition to the filter of this package.
	Redact func(string) string
}

// Result is how a command ended.
type Result struct {
	Exit   *int // nil if unknown
	Failed bool // reported as failed; implied by an Exit other than 0
	// Reason, if set, is why the command was ended, for example "timed out"
	// or "stopped". Otherwise it is looked for in the output.
	Reason string
	Output string
}

// Recorder collects and prints the record. It is safe for concurrent use.
type Recorder struct {
	lookupWait time.Duration
	opts       Options
	overhead   int // bytes of a log line besides its text
	secrets    secrets
	finish     sync.Once

	mu        sync.Mutex
	done      bool
	bytes     int
	lines     int
	open      []*command // oldest first
	pushed    bool
	pushUsed  budget // by live entries of pushes
	failedOut bool   // failed commands are left out
	allOut    bool   // pushes, too
	leftOut   int
	late      [][]string
	running   bool // a turn
	completed bool // the last turn ended by itself
	text      message
	recent    [5]message // nonblank texts before text, newest first
	notes     []string
	pushFacts []string // the last pushes, for Report
	// modelEvents are the last model events (see ModelEvent), for Report;
	// modelCount counts all of them.
	modelEvents []string
	modelCount  int
}

type budget struct{ bytes, lines int }

// command is one that has not ended.
type command struct {
	id     string
	text   string
	pushes []push
	handIn bool // the command hands the work item in
}

// New returns a Recorder that prints to the standard logger.
func New(opts Options) *Recorder {
	if opts.HandIn == "" {
		opts.HandIn = defaultHandIn
	}
	return &Recorder{
		opts:       opts,
		overhead:   logTimeBytes + len(opts.Prefix),
		lookupWait: defaultLookupWait,
	}
}

func (r *Recorder) off() bool { return r == nil || r.opts.Off }

// guard keeps a failure of the record away from the worker. The cause is not
// logged, because it could contain what was to be filtered.
func (r *Recorder) guard() {
	if recover() != nil {
		defer func() { _ = recover() }()
		log.Printf("%sthe record could not be written", r.opts.Prefix)
	}
}

// AddSecrets adds values, and files with credentials, that must not be printed.
// The files are read again later, because credentials can be rotated.
func (r *Recorder) AddSecrets(values, files []string) {
	if r == nil {
		return
	}
	defer r.guard()
	r.secrets.add(values, files)
	r.secrets.refresh(2 * time.Second)
}

// TurnStarted notes that the agent was prompted.
func (r *Recorder) TurnStarted() {
	if r.off() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextText()
	r.running, r.completed = true, false
}

// TurnEnded notes the end of a turn; ok means that the agent ended it itself.
func (r *Recorder) TurnEnded(ok bool) {
	if r.off() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running, r.completed = false, ok
}

// Note adds a line of the runner, such as what it saved, to the end part. It
// returns false if the line will not be printed: without a record, or after
// Finish.
func (r *Recorder) Note(line string) bool {
	if r.off() {
		return false
	}
	defer r.guard()
	line = cutChars(strings.ReplaceAll(r.filter(line), "\n", " "), maxGitLineChars)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done || len(r.notes) == maxNotes {
		return false
	}
	r.notes = append(r.notes, line)
	return true
}

// Secret tells whether the filter would hide anything in a text, such as a
// diff that is about to be pushed. If the check fails, it says yes. It also
// works with Options.Off.
func (r *Recorder) Secret(s string) (found bool) {
	if r == nil {
		return false
	}
	defer func() {
		if recover() != nil {
			found = true
		}
	}()
	r.secrets.refreshAfter(time.Second)
	s = clean(s)
	if r.opts.Redact != nil && r.opts.Redact(s) != s {
		return true
	}
	return hideFormats(r.secrets.hide(s)) != s
}

// Text adds to the agent's current message.
func (r *Recorder) Text(s string) {
	if r.off() || s == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resume()
	r.text.add(s)
}

// ToolCalled notes a tool call, which ends the agent's current message.
func (r *Recorder) ToolCalled() {
	if r.off() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resume()
	r.nextText()
}

// resume notices a turn that the agent started by itself.
func (r *Recorder) resume() {
	if !r.running {
		r.nextText()
		r.running, r.completed = true, false
	}
}

func (r *Recorder) nextText() {
	if !r.text.blank() {
		copy(r.recent[1:], r.recent[:])
		r.recent[0] = r.text
	}
	r.text = message{}
}

// Command notes a command that the agent runs. It can be called again for the
// same id once the text is known; "" means unknown.
func (r *Recorder) Command(id, text string) {
	if r.off() {
		return
	}
	defer r.guard()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	c := r.find(id)
	if c == nil {
		if len(r.open) == maxOpen {
			r.abandon(r.open[0])
			r.open = r.open[1:]
		}
		c = &command{id: id}
		r.open = append(r.open, c)
	}
	if text == "" || text == c.text {
		return
	}
	c.text = text
	c.pushes = r.findPushes(text)
	c.handIn = runsHandIn(text, r.opts.HandIn)
	for _, p := range c.pushes {
		r.pushed = r.pushed || !p.dryRun
	}
}

// CommandEnded notes the end of a command and prints it if it pushed or failed.
func (r *Recorder) CommandEnded(id string, res Result) {
	if r.off() {
		return
	}
	defer r.guard()
	r.mu.Lock()
	c := r.find(id)
	if c == nil || r.done {
		r.mu.Unlock()
		return
	}
	text, pushes, handIn := c.text, c.pushes, c.handIn
	r.mu.Unlock()

	failed := res.Failed
	if res.Exit != nil {
		failed = *res.Exit != 0
	}
	// Not under the lock: until it is printed, the command counts as running.
	type entry struct {
		lines []string
		push  bool
	}
	var entries []entry
	var pushLines [][]string
	if failed || len(pushes) > 0 || handIn {
		r.secrets.refresh(refreshWait)
		explained := false
		for _, e := range r.describePushes(pushes, res) {
			entries = append(entries, entry{e.lines, true})
			pushLines = append(pushLines, e.lines)
			explained = explained || e.explains
		}
		// A hand-in uses the budget of pushes, so that failed commands
		// cannot crowd it out.
		switch {
		case handIn && !failed && res.Exit == nil:
			entries = append(entries, entry{[]string{"hand-in command, result unknown: " + r.handInLine(text)}, true})
		case handIn && !failed:
			entries = append(entries, entry{[]string{"hand-in command: " + r.handInLine(text)}, true})
		case handIn && !explained:
			entries = append(entries, entry{[]string{"hand-in command failed, " + failureHow(res) + ": " + r.handInLine(text)}, true})
		case failed && !explained:
			entries = append(entries, entry{[]string{r.describeFailure(text, res)}, false})
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return
	}
	for i, o := range r.open {
		if o == c {
			r.open = append(r.open[:i:i], r.open[i+1:]...)
			break
		}
	}
	for _, e := range entries {
		r.entry(e.lines, e.push)
	}
	for _, l := range pushLines {
		r.notePush(l)
	}
}

func (r *Recorder) find(id string) *command {
	for _, c := range r.open {
		if c.id == id {
			return c
		}
	}
	return nil
}

// abandon prints the pushes and the hand-in of a command whose end was not
// seen. Flow stops the worker as soon as a hand-in succeeds, so the hand-in
// command often has not ended when Finish runs.
func (r *Recorder) abandon(c *command) {
	for _, p := range c.pushes {
		r.entry([]string{"git push, result unknown (it had not ended): " + r.describeTarget(p, "")}, true)
	}
	if c.handIn {
		r.entry([]string{"hand-in command, result unknown (it had not ended): " + r.handInLine(c.text)}, true)
	}
}

func (r *Recorder) describeFailure(text string, res Result) string {
	return "command failed, " + failureHow(res) + ": " + r.commandLine(text)
}

// failureHow says how a failed command ended.
func failureHow(res Result) string {
	reason := res.Reason
	if reason == "" {
		reason = endReason(res.Output)
	}
	how := "exit code unknown"
	switch {
	case res.Exit != nil && reason != "":
		how = fmt.Sprintf("exit code %d (%s)", *res.Exit, reason)
	case res.Exit != nil:
		how = fmt.Sprint("exit code ", *res.Exit)
	case reason != "":
		how = reason
	}
	return how
}

// Lines of agent tools about a command that they ended.
var (
	timedOutLine = regexp.MustCompile(`(?im)^[ \t]*(?:<error>[ \t]*)?(?:command timed out|exit_code: \d+ \(timed out)\b`)
	stoppedLine  = regexp.MustCompile(`(?im)^[ \t]*(?:<error>[ \t]*)?(?:command killed|command was (?:killed|aborted|stopped|interrupted)|\[request interrupted by user)\b`)
)

// endReason returns why a tool ended a command, if its output says so.
func endReason(output string) string {
	switch {
	case timedOutLine.MatchString(output):
		return "timed out"
	case stoppedLine.MatchString(output):
		return "stopped"
	}
	return ""
}

// commandLine returns the first line of a command.
func (r *Recorder) commandLine(text string) string {
	switch {
	case strings.TrimSpace(text) == "":
		return "(command unknown)"
	case len(text) > maxCommandBytes:
		// Cutting before the filter could hide a secret from it.
		return fmt.Sprintf("(not shown: longer than %d KiB)", maxCommandBytes>>10)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(r.filter(text)), "\n")
	return cutChars(line, maxCommandChars)
}

// runsHandIn tells whether a command hands the work item in, with the
// transition handIn.
func runsHandIn(text, handIn string) bool {
	if !strings.Contains(text, handIn) || len(text) > maxCommandBytes {
		return false
	}
	return parseHandIn(text, handIn, 0)
}

// handInLine returns the line of a command that hands in: the first one that
// names the transition, else the first one.
func (r *Recorder) handInLine(text string) string {
	switch {
	case strings.TrimSpace(text) == "":
		return "(command unknown)"
	case len(text) > maxCommandBytes:
		// Cutting before the filter could hide a secret from it.
		return fmt.Sprintf("(not shown: longer than %d KiB)", maxCommandBytes>>10)
	}
	lines := strings.Split(strings.TrimSpace(r.filter(text)), "\n")
	line := lines[0]
	for _, l := range lines {
		if strings.Contains(l, r.opts.HandIn) {
			line = l
			break
		}
	}
	return cutChars(strings.TrimSpace(line), maxCommandChars)
}

// entry prints one live entry, or keeps it for the end if the limit is reached.
// Failed commands reach it earlier, because the push before a hand-in matters
// more than they do.
func (r *Recorder) entry(lines []string, push bool) {
	// There is always room left for the notices that were not printed yet.
	room := budget{maxLiveBytes - r.bytes - len(lateNotice) - r.overhead, maxLiveLines - r.lines - 1}
	if !r.failedOut {
		room.bytes -= len(failedNotice) + r.overhead
		room.lines--
	}
	if !push {
		room.bytes -= max(pushBytes-r.pushUsed.bytes, 0)
		room.lines -= max(pushLines-r.pushUsed.lines, 0)
	}
	fits := func(lines []string) bool {
		return r.size(lines) <= room.bytes && len(lines) <= room.lines
	}
	if push && !r.allOut && !fits(lines) {
		// The result matters more than all of git's lines.
		for n := len(lines) - 1; n > 0; n-- {
			short := append(lines[:n:n], fmt.Sprintf("git: (%d more lines left out)", len(lines)-n))
			if fits(short) {
				lines = short
				break
			}
		}
	}
	if !r.allOut && (push || !r.failedOut) && fits(lines) {
		r.print(lines...)
		if push {
			r.pushUsed.bytes += r.size(lines)
			r.pushUsed.lines += len(lines)
		}
		return
	}
	switch {
	case push && !r.allOut:
		r.allOut = true
		r.print(lateNotice)
	case !r.allOut && !r.failedOut:
		r.failedOut = true
		r.print(failedNotice)
	}
	r.leftOut++
	r.late = append(r.late, lines[:min(len(lines), 2)])
	if len(r.late) > maxLate {
		r.late = r.late[1:]
	}
}

// size returns how many bytes of the log lines take.
func (r *Recorder) size(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + r.overhead
	}
	return n
}

func (r *Recorder) print(lines ...string) {
	for _, l := range lines {
		log.Print(r.opts.Prefix + l)
		r.bytes += len(l) + r.overhead
		r.lines++
	}
}

// Finish prints the end part. Nothing is printed after it. It does not wait for
// anything but the printing, and later calls only wait for the first one.
func (r *Recorder) Finish() {
	if r.off() {
		return
	}
	r.finish.Do(func() {
		defer r.guard()
		r.secrets.refresh(refreshWait)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.done = true
		for _, c := range r.open {
			r.abandon(c)
		}
		r.print(StartLine)
		r.printLate()
		if !r.pushed && !r.opts.NoGit {
			r.print("No git push was run")
		}
		for _, n := range r.notes {
			r.print(n)
		}
		r.printMessage()
		r.print(EndLine)
	})
}

func (r *Recorder) printLate() {
	if r.leftOut == 0 {
		return
	}
	// The newest ones that fit.
	first, size, count := len(r.late), 0, 0
	for first > 0 {
		size += r.size(r.late[first-1])
		if size+100+r.overhead > maxLateBytes {
			break
		}
		first--
		count++
	}
	r.print(fmt.Sprintf("%d entries were left out, the last %d of them:", r.leftOut, count))
	for _, e := range r.late[first:] {
		r.print(e...)
	}
}

func (r *Recorder) printMessage() {
	text, title := r.text, "final message:"
	var longer message
	if r.running || !r.completed || text.blank() {
		title = "last text the agent wrote:"
		r.nextText()
		text = r.recent[0]
		// Short progress notes between tool calls can follow the actual report.
		for _, prev := range r.recent[1:] {
			if prev.size > text.size && prev.size > longer.size {
				longer = prev
			}
		}
	}
	if text.blank() {
		r.print("no final message: the agent wrote no text")
		return
	}
	if longer.size == 0 {
		r.printText(title, text, maxMessageBytes, 1)
		return
	}
	// Reserve half for the earlier text, plus anything the latest didn't use.
	used := r.printText(title, text, maxMessageBytes/2, 2)
	r.printText("longest recent text the agent wrote:", longer, maxMessageBytes-used, 1)
}

func (r *Recorder) printText(title string, text message, budget, parts int) int {
	r.print(title)
	const mark = "| " // no line of the message can pass for one of the record
	room := (maxBytes - r.bytes - len(EndLine) - r.overhead) / parts
	count := (maxLines - r.lines - 1) / parts
	used := 0
	for _, l := range cutMiddle(r.messageLines(text), budget, room, count, r.overhead+len(mark)) {
		r.print(mark + l)
		used += len(l) + 1
	}
	return used
}

// messageLines filters the whole message and splits it into lines.
func (r *Recorder) messageLines(m message) []string {
	text := r.filter(string(m.head))
	if m.tail != nil {
		// A secret can be split where the middle was dropped, so the text next
		// to it is dropped too.
		const edge = 4 << 10
		tail := r.filter(string(m.tail))
		text = strings.ToValidUTF8(text[:max(len(text)-edge, 0)], "") +
			"\n[... the middle of a very long message was not kept ...]\n" +
			strings.ToValidUTF8(tail[min(edge, len(tail)):], "")
	}
	var lines []string
	blank := true
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		l = strings.TrimRight(l, " ")
		if l == "" && blank {
			continue
		}
		blank = l == ""
		lines = append(lines, l)
	}
	return lines
}

// message is a text of which only the start and the end are kept if it is long.
type message struct {
	head, tail []byte
	size       int
}

func (m *message) add(s string) {
	m.size += len(s)
	if m.tail == nil && len(m.head)+len(s) <= maxTextBytes {
		m.head = append(m.head, s...)
		return
	}
	if m.tail == nil {
		n := maxTextBytes - len(m.head)
		m.head = append(m.head, s[:n]...)
		m.tail = []byte{}
		s = s[n:]
	}
	m.tail = append(m.tail, s...)
	if len(m.tail) > 2*maxTextBytes {
		m.tail = append([]byte{}, m.tail[len(m.tail)-maxTextBytes:]...)
	}
}

func (m *message) blank() bool {
	return m.tail == nil && strings.TrimSpace(string(m.head)) == ""
}

// cutMiddle drops lines, and parts of lines, from the middle until the text has
// at most maxText bytes, and at most room bytes if every line takes overhead
// more.
func cutMiddle(lines []string, maxText, room, count, overhead int) []string {
	text, total := 0, 0
	for _, l := range lines {
		text += len(l) + 1
		total += len(l) + overhead
	}
	if text <= maxText && total <= room && len(lines) <= count {
		return lines
	}
	const omitted = "[... %d bytes left out ...]"
	maxText -= len(omitted) + 10
	room -= len(omitted) + 10 + overhead
	count--
	if count < 2 || room < 2*overhead {
		return nil
	}

	// take returns lines from one end, with at most half of everything.
	take := func(lines []string, fromEnd bool) (out []string, size int) {
		text, room, count := maxText/2, room/2, count/2
		for len(lines) > 0 && len(out) < count {
			i := 0
			if fromEnd {
				i = len(lines) - 1
			}
			l := lines[i]
			fits := min(text-1, room-overhead)
			if len(l) > fits {
				if fits >= 20 {
					if fromEnd {
						l = strings.ToValidUTF8(l[len(l)-fits:], "")
					} else {
						l = strings.ToValidUTF8(l[:fits], "")
					}
					out = append(out, l)
					size += len(l)
				}
				break
			}
			out = append(out, l)
			size += len(l) + 1
			text -= len(l) + 1
			room -= len(l) + overhead
			if fromEnd {
				lines = lines[:i]
			} else {
				lines = lines[1:]
			}
		}
		return out, size
	}
	head, headSize := take(lines, false)
	tail, tailSize := take(lines, true)
	out := append(head, fmt.Sprintf(omitted, max(text-headSize-tailSize, 0)))
	for i := len(tail) - 1; i >= 0; i-- {
		out = append(out, tail[i])
	}
	return out
}

// cutChars shortens a line to n characters.
func cutChars(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// fakeMarker finds what could pass for StartLine or EndLine.
var fakeMarker = regexp.MustCompile(`(?i)=+\s*worker record`)

// Filter removes the secrets from a text that the worker logs besides the
// record, such as an error of the provider. It also works with Options.Off.
func (r *Recorder) Filter(s string) (out string) {
	if r == nil {
		return s
	}
	defer func() {
		if recover() != nil {
			out = "(not shown: the filter failed)"
		}
	}()
	r.secrets.refreshAfter(time.Second)
	return r.filter(s)
}

// filter cleans a complete text and removes the secrets. Only what it returns
// may be cut and printed.
func (r *Recorder) filter(s string) string {
	s = clean(s)
	if r.opts.Redact != nil {
		s = r.opts.Redact(s)
	}
	s = hideFormats(r.secrets.hide(s))
	return fakeMarker.ReplaceAllString(s, "(worker record)")
}
