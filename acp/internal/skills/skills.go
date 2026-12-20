// SPDX-License-Identifier: Apache-2.0

// Package skills holds the built-in guides for agents, printed by `adjutant
// skills`. They are part of the binary, so reading one needs no configuration,
// network or running runner.
//
// The acp and native modules are separate, so each has its own copy. Guides
// differ only where the runners do.
package skills

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

// Command is the subcommand of adjutant that RunCLI handles.
const Command = "skills"

const usage = `Usage: adjutant skills list
       adjutant skills show <name>

Built-in guides for agents that run in Adjutant. They work everywhere, without
configuration, network or a running runner.

  list   one line per guide: name, tab, description
  show   print a guide as Markdown
`

//go:embed *.md
var files embed.FS

// Skill is a guide: Markdown with name and description as frontmatter.
type Skill struct {
	Name, Description string
	Content           string // the whole file
}

// All returns the skills sorted by name.
func All() ([]Skill, error) {
	entries, err := fs.ReadDir(files, ".") // sorted by file name
	if err != nil {
		return nil, err
	}
	var list []Skill
	for _, e := range entries {
		data, err := fs.ReadFile(files, e.Name())
		if err != nil {
			return nil, err
		}
		s, err := parse(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if s.Name+".md" != e.Name() {
			return nil, fmt.Errorf("%s: the name in it is %q", e.Name(), s.Name)
		}
		list = append(list, s)
	}
	return list, nil
}

// parse reads the frontmatter: one "key: value" per line between --- lines.
func parse(content string) (Skill, error) {
	s := Skill{Content: content}
	rest, ok := strings.CutPrefix(content, "---\n")
	head, _, closed := strings.Cut(rest, "\n---\n")
	if !ok || !closed {
		return s, errors.New("no frontmatter")
	}
	for line := range strings.SplitSeq(head, "\n") {
		key, value, _ := strings.Cut(line, ":")
		switch value = strings.TrimSpace(value); key {
		case "name":
			s.Name = value
		case "description":
			s.Description = value
		}
	}
	if s.Name == "" || s.Description == "" {
		return s, errors.New("the frontmatter needs name and description")
	}
	return s, nil
}

// RunCLI runs `adjutant skills` with args and returns the exit code: 0 on
// success, 1 for an unknown skill, 2 on usage errors.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	usageError := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "adjutant skills: "+format+"\n%s", append(a, usage)...)
		return 2
	}
	isHelp := func(arg string) bool { return arg == "-h" || arg == "--help" }
	if len(args) == 0 || len(args) == 1 && (isHelp(args[0]) || args[0] == "help") ||
		len(args) == 2 && (args[0] == "list" || args[0] == "show") && isHelp(args[1]) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch {
	case args[0] != "list" && args[0] != "show":
		return usageError("unknown subcommand %q", args[0])
	case args[0] == "list" && len(args) != 1:
		return usageError("list takes no arguments")
	case args[0] == "show" && len(args) != 2:
		return usageError("show takes one skill name")
	}

	list, err := All()
	if err != nil {
		fmt.Fprintf(stderr, "adjutant skills: %v\n", err)
		return 1
	}
	for _, s := range list {
		if args[0] == "list" {
			fmt.Fprintf(stdout, "%s\t%s\n", s.Name, s.Description)
		} else if s.Name == args[1] {
			fmt.Fprint(stdout, s.Content)
			return 0
		}
	}
	if args[0] == "show" {
		fmt.Fprintf(stderr, "adjutant skills: no such skill: %s (see `adjutant skills list`)\n", args[1])
		return 1
	}
	return 0
}
