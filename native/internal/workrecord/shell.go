// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// push is one `git push` in a command.
type push struct {
	dir    string // where it runs, "" for the workspace, unknownDir if not known
	remote string
	refs   []string // refspecs, or options such as --tags
	dryRun bool
	// sure means that the command can only succeed if this push did.
	sure bool
}

const (
	unknownDir = "?"
	maxNesting = 5
)

// simpleCommand is one command of a shell script, with the operators around it.
type simpleCommand struct {
	words         []string
	before, after string
	nested        []string // scripts in $(...) and `...`
}

// parsePushes returns the pushes in a shell script. Scripts that the command
// runs, git aliases and words the shell has yet to expand are not followed.
func parsePushes(script string, depth int) []push {
	if depth > maxNesting {
		return nil
	}
	cmds := splitShell(script)
	dir := ""
	var out []push
	for i, c := range cmds {
		for _, n := range c.nested {
			for _, p := range parsePushes(n, depth+1) {
				p.sure = false
				out = append(out, p)
			}
		}
		// sure: every other command around it is joined with &&.
		sure := true
		for j, o := range cmds {
			last := j == len(cmds)-1
			if o.after != "&&" && !(last && (o.after == "" || o.after == ";" || o.after == "\n")) && j >= i {
				sure = false
			}
			if j <= i && o.before == "||" {
				sure = false
			}
		}
		words, plain := stripPrefix(c.words)
		sure = sure && plain
		if len(words) == 0 {
			continue
		}
		switch name := path.Base(words[0]); {
		case name == "cd" || name == "pushd":
			dir = joinDir(dir, words[1:])
		case name == "git":
			if p, ok := parsePush(words[1:], dir); ok {
				p.sure = sure
				out = append(out, p)
			}
		case name == "eval" || isShell(name):
			inner := strings.Join(words[1:], " ")
			if name != "eval" {
				inner = shellScript(words[1:])
			}
			for _, p := range parsePushes(inner, depth+1) {
				p.sure = p.sure && sure
				if p.dir == "" {
					p.dir = dir
				}
				out = append(out, p)
			}
		}
	}
	return out
}

// defaultHandIn is the Flow transition with which a worker hands in, unless
// Options.HandIn names another one.
const defaultHandIn = "trn_df_review"

// parseHandIn tells whether a shell script runs a hand-in: `flow ... transition
// ... <handIn>`, with the arguments in any order. Words in quotes,
// here-documents and comments are not commands, so they do not count.
func parseHandIn(script, handIn string, depth int) bool {
	if depth > maxNesting {
		return false
	}
	for _, c := range splitShell(script) {
		for _, n := range c.nested {
			if parseHandIn(n, handIn, depth+1) {
				return true
			}
		}
		words, _ := stripPrefix(c.words)
		if len(words) == 0 {
			continue
		}
		switch name := path.Base(words[0]); {
		case name == "flow":
			if isHandInArgs(words[1:], handIn) {
				return true
			}
		case name == "eval":
			if parseHandIn(strings.Join(words[1:], " "), handIn, depth+1) {
				return true
			}
		case isShell(name):
			if parseHandIn(shellScript(words[1:]), handIn, depth+1) {
				return true
			}
		}
	}
	return false
}

// isHandInArgs reads the arguments of flow.
func isHandInArgs(args []string, handIn string) bool {
	transition, review := false, false
	for _, a := range args {
		switch {
		case a == "transition", a == "--transition":
			transition = true
		case a == "--transition="+handIn:
			transition, review = true, true
		case a == handIn:
			review = true
		}
	}
	return transition && review
}

func isShell(name string) bool { return slices.Contains([]string{"sh", "bash", "dash", "zsh"}, name) }

// shellScript returns the script of `bash -c script`.
func shellScript(args []string) string {
	for i, a := range args {
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func joinDir(dir string, args []string) string {
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
		args = args[1:]
	}
	if len(args) != 1 || dir == unknownDir || strings.ContainsAny(args[0], "$`~*") || args[0] == "-" {
		return unknownDir
	}
	if path.IsAbs(args[0]) {
		return args[0]
	}
	return path.Join(dir, args[0])
}

var (
	assignment = regexp.MustCompile(`^[A-Za-z_]\w*\+?=`)
	// Commands that run the command in their arguments.
	wrappers = []string{"env", "sudo", "timeout", "nice", "nohup", "command", "exec", "stdbuf", "setsid", "ionice", "xargs", "mise"}
)

// stripPrefix removes what stands before the name of the command. plain is
// false if the result of the command does not decide that of the script.
func stripPrefix(words []string) (rest []string, plain bool) {
	plain = true
	for len(words) > 0 {
		switch w := words[0]; {
		case assignment.MatchString(w), w == "{", w == "time":
		case slices.Contains([]string{"if", "then", "elif", "else", "while", "until", "do", "!"}, w):
			plain = false
		case slices.Contains(wrappers, path.Base(w)):
			i := slices.IndexFunc(words, func(a string) bool {
				name := path.Base(a)
				return name == "git" || name == "flow" || isShell(name)
			})
			if i < 0 {
				return nil, plain
			}
			return words[i:], plain
		default:
			return words, plain
		}
		words = words[1:]
	}
	return nil, plain
}

// parsePush reads the arguments of git.
func parsePush(args []string, dir string) (push, bool) {
	p := push{dir: dir}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		takesValue := slices.Contains([]string{"-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path", "--config-env"}, args[0])
		switch {
		case args[0] == "-C" && len(args) > 1:
			p.dir = joinDir(p.dir, args[1:2])
		case strings.HasPrefix(args[0], "--git-dir"), strings.HasPrefix(args[0], "--work-tree"):
			p.dir = unknownDir
		}
		args = args[1:]
		if takesValue && len(args) > 0 {
			args = args[1:]
		}
	}
	if len(args) == 0 || args[0] != "push" {
		return push{}, false
	}
	args = args[1:]
	options := true
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case options && a == "--":
			options = false
		case options && (a == "-n" || a == "--dry-run"):
			p.dryRun = true
		case options && (a == "--tags" || a == "--all" || a == "--mirror" || a == "--branches"):
			p.refs = append(p.refs, a)
		case options && slices.Contains([]string{"-o", "--push-option", "--receive-pack", "--exec"}, a):
			i++
		case options && a == "--repo" && i+1 < len(args):
			i++
			p.remote = args[i]
		case options && strings.HasPrefix(a, "-"):
		case p.remote == "":
			p.remote = a
		default:
			p.refs = append(p.refs, a)
		}
	}
	return p, true
}

// splitShell splits a script into its commands. It knows quotes, comments,
// redirections and here-documents, but expands nothing.
func splitShell(s string) []simpleCommand {
	var (
		out      []simpleCommand
		cmd      simpleCommand
		word     strings.Builder
		inWord   bool
		dropNext bool // the next word belongs to a redirection
		heredocs []heredoc
		docNext  *heredoc
	)
	endWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		word.Reset()
		inWord = false
		switch {
		case docNext != nil:
			docNext.end = w
			heredocs = append(heredocs, *docNext)
			docNext = nil
		case dropNext:
			dropNext = false
		default:
			cmd.words = append(cmd.words, w)
		}
	}
	endCommand := func(op string) {
		endWord()
		dropNext, docNext = false, nil
		if len(cmd.words) == 0 && len(cmd.nested) == 0 {
			// An operator after another one, such as the line end after "&&".
			if op != "\n" && op != "" {
				cmd.before = op
				if len(out) > 0 && out[len(out)-1].after != "&&" {
					out[len(out)-1].after = op
				}
			}
			return
		}
		cmd.after = op
		out = append(out, cmd)
		cmd = simpleCommand{before: op}
	}
	for i := 0; i < len(s); {
		c := s[i]
		rest := s[i:]
		switch {
		case c == '\\':
			if i+1 < len(s) && s[i+1] != '\n' {
				word.WriteByte(s[i+1])
				inWord = true
			}
			i += 2
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				end = len(s) - i - 1
			}
			word.WriteString(s[i+1 : i+1+end])
			inWord = true
			i += end + 2
		case c == '"':
			inWord = true
			i++
			for i < len(s) && s[i] != '"' {
				switch {
				case s[i] == '\\' && i+1 < len(s):
					if s[i+1] != '\n' {
						word.WriteByte(s[i+1])
					}
					i += 2
				case s[i] == '`' || strings.HasPrefix(s[i:], "$("):
					inner, n := substitution(s[i:])
					cmd.nested = append(cmd.nested, inner)
					word.WriteString(s[i : i+n])
					i += n
				default:
					word.WriteByte(s[i])
					i++
				}
			}
			i++
		case c == '`', strings.HasPrefix(rest, "$("), strings.HasPrefix(rest, "<("), strings.HasPrefix(rest, ">("):
			inner, n := substitution(rest)
			cmd.nested = append(cmd.nested, inner)
			word.WriteString(rest[:n])
			inWord = true
			i += n
		case c == '#' && !inWord:
			if n := strings.IndexByte(rest, '\n'); n >= 0 {
				i += n
			} else {
				i = len(s)
			}
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
			i++
		case c == '\n':
			endCommand("\n")
			i++
			for _, h := range heredocs {
				i = h.skip(s, i)
			}
			heredocs = nil
		case c == '<' || c == '>' || strings.HasPrefix(rest, "&>"):
			if strings.Trim(word.String(), "0123456789") == "" {
				word.Reset() // the number of a file descriptor
				inWord = false
			}
			endWord()
			n := 1
			for n < len(rest) && n < 3 && strings.IndexByte("<>&|", rest[n]) >= 0 {
				n++
			}
			if rest[:n] == "<<" {
				docNext = &heredoc{}
				if strings.HasPrefix(rest[n:], "-") {
					docNext.tabs = true
					n++
				}
			} else {
				dropNext = true
			}
			i += n
		case c == ';' || c == '&' || c == '|' || c == '(' || c == ')':
			n := 1
			if len(rest) > 1 && (rest[1] == c && c != '(' && c != ')' || rest[:2] == "|&") {
				n = 2
			}
			endCommand(rest[:n])
			i += n
		default:
			word.WriteByte(c)
			inWord = true
			i++
		}
	}
	endCommand("")
	return out
}

type heredoc struct {
	end  string
	tabs bool // <<-
}

// skip returns the position after the here-document that starts at i.
func (h heredoc) skip(s string, i int) int {
	for i < len(s) {
		line, _, _ := strings.Cut(s[i:], "\n")
		i = min(i+len(line)+1, len(s))
		if h.tabs {
			line = strings.TrimLeft(line, "\t")
		}
		if line == h.end {
			break
		}
	}
	return i
}

// substitution returns the script in the $(...), <(...) or `...` at the start
// of s, and the length of all of it.
func substitution(s string) (inner string, n int) {
	if s[0] == '`' {
		end := strings.IndexByte(s[1:], '`')
		if end < 0 {
			return s[1:], len(s)
		}
		return s[1 : 1+end], end + 2
	}
	depth := 0
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'':
			if end := strings.IndexByte(s[i+1:], '\''); end >= 0 {
				i += end + 1
			}
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return s[2:i], i + 1
			}
		}
	}
	return s[2:], len(s)
}
