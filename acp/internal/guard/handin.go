// SPDX-License-Identifier: Apache-2.0

package guard

import (
	"path"
	"strings"
)

// handInTransition is the Flow transition that hands a work item in.
const handInTransition = "trn_df_review"

// IsHandIn tells whether command runs `flow ... transition` with the hand-in
// transition (trn_df_review), in any order of the arguments. Text in heredocs,
// in quotes and in comments is not a command, so it never counts.
func IsHandIn(command string) bool {
	for _, words := range simpleCommands(stripHeredocs(command)) {
		if isHandInCall(words) {
			return true
		}
	}
	return false
}

func isHandInCall(words []shellWord) bool {
	i := programIndex(words)
	if i < 0 || path.Base(words[i].text) != "flow" {
		return false
	}
	transition, review := false, false
	for _, w := range words[i+1:] {
		switch {
		case w.text == "transition":
			transition = true
		case w.text == handInTransition, strings.HasSuffix(w.text, "="+handInTransition):
			review = true
		}
	}
	return transition && review
}

// programIndex is the index of the program a simple command runs, after
// variable assignments and commands that run their arguments (-1 for none).
func programIndex(words []shellWord) int {
	skipFlags := func(i int) int {
		for i < len(words) && strings.HasPrefix(words[i].text, "-") {
			i++
		}
		return i
	}
	for i := 0; i < len(words); {
		w := words[i]
		switch {
		case w.quoted:
			return i
		case isAssignment(w.text):
			i++
		case w.text == "env" || w.text == "command" || w.text == "exec" || w.text == "time" || w.text == "nice" || w.text == "sudo":
			i = skipFlags(i + 1)
		case w.text == "timeout":
			i = skipFlags(i+1) + 1 // and the duration
		default:
			return i
		}
	}
	return -1
}

func isAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	if !ok || name == "" {
		return false
	}
	for i, c := range name {
		if c != '_' && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// shellWord is a word of a shell command without its quotes. quoted tells that
// some of it was quoted.
type shellWord struct {
	text   string
	quoted bool
}

// simpleCommands splits a shell script into its simple commands: the words
// between ; & | ( ) ` and newlines outside quotes. Comments are left out.
func simpleCommands(s string) [][]shellWord {
	var (
		cmds  [][]shellWord
		words []shellWord
		word  strings.Builder
		in    bool // in a word
		quote bool // the word has quoted text
	)
	endWord := func() {
		if in {
			words = append(words, shellWord{text: word.String(), quoted: quote})
		}
		word.Reset()
		in, quote = false, false
	}
	endCmd := func() {
		endWord()
		if len(words) > 0 {
			cmds = append(cmds, words)
		}
		words = nil
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			if i+1 < len(s) {
				i++
				if s[i] != '\n' {
					word.WriteByte(s[i])
					in = true
				}
			}
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				end = len(s) - i - 1
			}
			word.WriteString(s[i+1 : i+1+end])
			i += end + 1
			in, quote = true, true
		case c == '"':
			j := i + 1
			for ; j < len(s) && s[j] != '"'; j++ {
				if s[j] == '\\' && j+1 < len(s) {
					j++
				}
				word.WriteByte(s[j])
			}
			i = j
			in, quote = true, true
		case c == '#' && !in:
			for i < len(s) && s[i] != '\n' {
				i++
			}
			endCmd()
		case strings.IndexByte(";&|()`\n", c) >= 0:
			endCmd()
		case c == ' ' || c == '\t':
			endWord()
		default:
			word.WriteByte(c)
			in = true
		}
	}
	endCmd()
	return cmds
}
