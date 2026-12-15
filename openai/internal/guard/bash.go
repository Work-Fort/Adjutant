// SPDX-License-Identifier: Apache-2.0

// Package guard enforces deterministic safety checks on shell commands before
// execution inside Adjutant agent runners.
package guard

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

const maxBareSleepSeconds = 60

var (
	reCommitMsgDouble = regexp.MustCompile(`\bgit\s+(?:commit|tag)\b[^\n]*?-m\s+"(?:\\.|[^"\\])*"`)
	reCommitMsgSingle = regexp.MustCompile(`\bgit\s+(?:commit|tag)\b[^\n]*?-m\s+'[^']*'`)

	reInfiniteWhile = regexp.MustCompile(`(?m)(?:^|[;&|(\n])\s*while\s+(?::|true|\[\s*1\s*\]|\[\[\s*1\s*\]\]|\(\(\s*1\s*\)\))(?:\s*;|\s+do\b|\s*$)`)
	reInfiniteFor   = regexp.MustCompile(`(?m)(?:^|[;&|(\n])\s*for\s*\(\(\s*;\s*;\s*\)\)`)
	reLoopWithSleep = regexp.MustCompile(`(?s)\b(?:until|while)\b.*?\bsleep\b`)
	reLoopBoundHint = regexp.MustCompile(`(?:(?:^|\s)timeout\s+\d+|\s-(?:lt|le|gt|ge)\s|\(\([^)]*(?:<|<=|>|>=|\+\+|--)[^)]*\)|\bseq\b|\{\s*\d+\.\.\d+\s*\})`)

	reSleepArg      = regexp.MustCompile(`(?:^|[;&|\s(])sleep\s+(\d+)([smhd]?)\b`)
	reSharkfinWatch = regexp.MustCompile(`(?:^|[;&|(\n])\s*(?:\S*/)?sharkfin\b([^\n;|&]*)`)
	reWatchBinary   = regexp.MustCompile(`(?m)(?:^|[;&|(\n])\s*(?:/usr/bin/|/bin/)?watch\s+`)
)

var (
	reRunnerCall = regexp.MustCompile(`(?:^|[;&|(\n])\s*(?:\S*/)?adjutant(?:-openai)?[ \t]+(?:bg|cron)[ \t]`)
	// Conditions that never end a loop, beyond reInfiniteWhile.
	reEndlessCondition = regexp.MustCompile(`(?m)(?:^|[;&|(\n])\s*(?:while\s+sleep\b|until\s+false\b)`)
	quotesToNewlines   = strings.NewReplacer("'", "\n", `"`, "\n")
)

// CheckBashCommand rejects unbounded polling loops, excessive sleeps, and
// in-container sharkfin watch calls before shell execution. The command given
// to `adjutant bg` is left to CheckBackgroundCommand, which the runner applies
// when it receives the job. The prompt given to `adjutant cron` is only text.
func CheckBashCommand(command string) error {
	return check(command, false)
}

// CheckBackgroundCommand is CheckBashCommand for a background job. A job does
// not block the turn and always has a timeout, so it may wait: long sleeps and
// polling loops with an exit condition are allowed, endless loops are not.
func CheckBackgroundCommand(command string) error {
	return check(command, true)
}

func check(command string, background bool) error {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil
	}

	sanitized := stripHeredocs(trimmed)
	sanitized = reCommitMsgDouble.ReplaceAllString(sanitized, "git commit -m <msg>")
	sanitized = reCommitMsgSingle.ReplaceAllString(sanitized, "git commit -m <msg>")

	if background {
		// The job is usually quoted (`bash -c '...'`), so look inside quotes too.
		script := quotesToNewlines.Replace(sanitized)
		if !reLoopBoundHint.MatchString(sanitized) && (reInfiniteWhile.MatchString(script) || reInfiniteFor.MatchString(script) || reEndlessCondition.MatchString(script)) {
			return errors.New("endless shell loop is prohibited in a background job; give the loop an exit condition (for example `until <check>; do sleep 30; done`)")
		}
	} else {
		sanitized = stripRunnerCalls(sanitized)
	}

	if reInfiniteWhile.MatchString(sanitized) || reInfiniteFor.MatchString(sanitized) {
		return errors.New("unbounded infinite shell loop (`while true` / `while :` / `for ((;;))`) is prohibited; check state once or use an explicit finite counter / `timeout`")
	}

	if !background && reLoopWithSleep.MatchString(sanitized) && !reLoopBoundHint.MatchString(sanitized) {
		return errors.New("unbounded polling loop (`until`/`while ... sleep`) is prohibited because it blocks message delivery; check status once and move on, or add an explicit `timeout` / finite retry counter")
	}

	for _, match := range reSleepArg.FindAllStringSubmatch(sanitized, -1) {
		if len(match) < 3 {
			continue
		}
		secs, ok := parseSleepSeconds(match[1], match[2])
		if ok && !background && secs > maxBareSleepSeconds {
			return fmt.Errorf("long bare `sleep` (%s%s > %ds) is prohibited; avoid blocking turns waiting on external timers", match[1], match[2], maxBareSleepSeconds)
		}
	}

	for _, match := range reSharkfinWatch.FindAllStringSubmatch(sanitized, -1) {
		if len(match) < 2 {
			continue
		}
		if hasForbiddenSharkfinWatch(match[1]) {
			return errors.New("`sharkfin watch` is managed by the Adjutant supervisor and must not be invoked inside agent tool calls (only `watch list|add|set|remove` subcommands are allowed)")
		}
	}

	if reWatchBinary.MatchString(sanitized) {
		return errors.New("interactive `watch` command blocks indefinitely and is prohibited inside agent tool calls")
	}

	return nil
}

// stripRunnerCalls removes the arguments of every `adjutant bg` and `adjutant
// cron` call. Calls containing unquoted parentheses or a command substitution
// are kept, because the shell runs those parts in the foreground.
func stripRunnerCalls(s string) string {
	var out strings.Builder
	for {
		loc := reRunnerCall.FindStringIndex(s)
		if loc == nil {
			break
		}
		end, ok := simpleCommandEnd(s, loc[1])
		out.WriteString(s[:loc[1]])
		if !ok {
			out.WriteString(s[loc[1]:end])
		}
		s = s[end:]
	}
	out.WriteString(s)
	return out.String()
}

// simpleCommandEnd returns the index of the unquoted operator or newline that
// ends the command whose arguments start at i. ok is false if the arguments
// run something themselves or a quote is not closed.
func simpleCommandEnd(s string, i int) (end int, ok bool) {
	ok = true
	var quote byte
	for ; i < len(s); i++ {
		c := s[i]
		switch {
		case quote == '\'':
			if c == '\'' {
				quote = 0
			}
		case c == '\\':
			i++
		case c == '`' || c == '(' && (quote == 0 || s[i-1] == '$'):
			ok = false
		case quote == '"':
			if c == '"' {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.IndexByte(";&|)\n", c) >= 0:
			return i, ok
		}
	}
	return len(s), ok && quote == 0
}

func hasForbiddenSharkfinWatch(argTail string) bool {
	fields := strings.Fields(argTail)
	for i := 0; i < len(fields); i++ {
		if fields[i] != "watch" {
			continue
		}
		for j := i + 1; j < len(fields); j++ {
			tok := fields[j]
			switch tok {
			case "list", "add", "set", "remove", "--help", "-h":
				return false
			}
			if !strings.HasPrefix(tok, "-") {
				break
			}
		}
		return true
	}
	return false
}

func parseSleepSeconds(numStr, unit string) (int, bool) {
	n, err := strconv.Atoi(numStr)
	if err != nil {
		return 0, false
	}
	switch unit {
	case "", "s":
		return n, true
	case "m":
		return n * 60, true
	case "h":
		return n * 3600, true
	case "d":
		return n * 86400, true
	default:
		return 0, false
	}
}

func stripHeredocs(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	var activeDelim string

	for _, line := range lines {
		if activeDelim != "" {
			if strings.TrimSpace(line) == activeDelim {
				activeDelim = ""
			}
			continue
		}
		out = append(out, line)
		if idx := strings.Index(line, "<<"); idx >= 0 {
			if delim := parseHeredocDelimiter(line[idx+2:]); delim != "" {
				activeDelim = delim
			}
		}
	}
	return strings.Join(out, "\n")
}

func parseHeredocDelimiter(rest string) string {
	rest = strings.TrimLeft(rest, "- \t")
	if rest == "" || strings.HasPrefix(rest, "<") {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c == '\'' || c == '"' {
			continue
		}
		if c == ' ' || c == '\t' || c == ';' || c == '&' || c == '|' || c == ')' {
			break
		}
		b.WriteByte(c)
	}
	delim := b.String()
	if delim == "" {
		return ""
	}
	return delim
}
