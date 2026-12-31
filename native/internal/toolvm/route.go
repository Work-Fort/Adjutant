// SPDX-License-Identifier: Apache-2.0

package toolvm

import (
	"errors"
	"slices"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/guard"
)

// runnerCLIs run beside the runner: they need its credentials, which the tool
// VM never gets.
var runnerCLIs = []string{"flow", "sharkfin", "hive", "combine", "adjutant", "websearch"}

// adjutantCommands are the subcommands of adjutant that an agent may run there.
var adjutantCommands = []string{"bg", "cron", "skills"}

var errRunnerCLI = errors.New("flow, sharkfin, hive, combine, adjutant (bg, cron, skills) and websearch run beside the runner, not in the tool VM. " +
	"Run each in a bash call of its own, as one plain command: no pipes, redirections, &&, variables, substitutions, globs or files of the tool VM. " +
	"Put special characters in single quotes; a heredoc with a quoted delimiter works as stdin")

// localCommand is a command that runs beside the runner, without a shell to
// interpret it.
type localCommand struct {
	args  []string
	stdin *string
}

// script is the command for bash, with every word quoted.
func (c localCommand) script() string {
	words := make([]string, len(c.args))
	for i, a := range c.args {
		words[i] = quote(a)
	}
	s := strings.Join(words, " ")
	if c.stdin != nil {
		s = "printf %s " + quote(*c.stdin) + " | " + s
	}
	return s
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// route decides where a command of the agent runs. It returns nil for the tool
// VM. Only one literal call of a runner CLI runs beside the runner: with any
// shell syntax the agent could run its own code there.
func route(command string) (*localCommand, error) {
	c, err := parseLiteral(command)
	if err == nil && slices.Contains(runnerCLIs, c.args[0]) {
		if c.args[0] == "adjutant" && (len(c.args) < 2 || !slices.Contains(adjutantCommands, c.args[1])) {
			return nil, errRunnerCLI
		}
		return c, nil
	}
	if slices.ContainsFunc(guard.Programs(command), func(p string) bool { return slices.Contains(runnerCLIs, p) }) {
		return nil, errRunnerCLI
	}
	return nil, nil
}

var errNotLiteral = errors.New("not a literal command")

// parseLiteral reads one simple command in which nothing is expanded. A final
// "2>&1" is dropped, because the output is merged anyway.
func parseLiteral(s string) (*localCommand, error) {
	s = strings.TrimSpace(s)
	c := &localCommand{}
	var word strings.Builder
	in := false
	end := func() {
		if in {
			c.args = append(c.args, word.String())
		}
		word.Reset()
		in = false
	}
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b == ' ' || b == '\t':
			end()
			if rest := s[i+1:]; rest == "2>&1" || strings.HasPrefix(rest, "2>&1 <<") {
				i += len("2>&1")
			}
		case b == '\\':
			if i++; i == len(s) {
				return nil, errNotLiteral
			}
			if s[i] != '\n' {
				word.WriteByte(s[i])
				in = true
			}
		case b == '\'':
			n := strings.IndexByte(s[i+1:], '\'')
			if n < 0 {
				return nil, errNotLiteral
			}
			word.WriteString(s[i+1 : i+1+n])
			i += n + 1
			in = true
		case b == '"':
			n, ok := doubleQuoted(s[i+1:], &word)
			if !ok {
				return nil, errNotLiteral
			}
			i += n
			in = true
		case b == '<' && strings.HasPrefix(s[i:], "<<") && !in:
			body, ok := heredoc(s[i+2:])
			if !ok || len(c.args) == 0 {
				return nil, errNotLiteral
			}
			c.stdin = &body
			return c, nil
		case strings.IndexByte("$`*?[{}()|&;<>\n\r\x00", b) >= 0, !in && (b == '#' || b == '~'):
			return nil, errNotLiteral
		default:
			word.WriteByte(b)
			in = true
		}
	}
	end()
	if len(c.args) == 0 {
		return nil, errNotLiteral
	}
	return c, nil
}

// doubleQuoted appends the text up to the closing quote and returns the length
// with it.
func doubleQuoted(s string, word *strings.Builder) (int, bool) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return i + 1, true
		case '$', '`':
			return 0, false
		case '\\':
			if i+1 == len(s) {
				return 0, false
			}
			i++
			switch s[i] {
			case '"', '\\', '$', '`':
				word.WriteByte(s[i])
			case '\n':
			default:
				word.WriteString(s[i-1 : i+1])
			}
		default:
			word.WriteByte(s[i])
		}
	}
	return 0, false
}

// heredoc reads what follows "<<": the delimiter, the body, and nothing more.
func heredoc(s string) (string, bool) {
	first, body, ok := strings.Cut(s, "\n")
	if !ok {
		return "", false
	}
	delim := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(first), " 2>&1"))
	literal := false
	if n := len(delim); n > 2 && (delim[0] == '\'' || delim[0] == '"') && delim[n-1] == delim[0] {
		delim, literal = delim[1:n-1], true
	}
	if delim == "" || strings.Trim(delim, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		return "", false
	}
	var out strings.Builder
	for {
		line, rest, more := strings.Cut(body, "\n")
		if line == delim {
			return out.String(), strings.TrimSpace(rest) == "" && (literal || !strings.ContainsAny(out.String(), "$`\\"))
		}
		if !more {
			return "", false
		}
		out.WriteString(line + "\n")
		body = rest
	}
}
