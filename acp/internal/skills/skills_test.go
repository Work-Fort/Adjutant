// SPDX-License-Identifier: Apache-2.0

package skills

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func run(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = RunCLI(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestListAndShow(t *testing.T) {
	paths, err := filepath.Glob("*.md")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no skills: %v", err)
	}
	code, list, errOut := run("list")
	if code != 0 || errOut != "" {
		t.Fatalf("list: code %d, stderr %q", code, errOut)
	}
	lines := strings.Split(strings.TrimSuffix(list, "\n"), "\n")
	if len(lines) != len(paths) || !slices.IsSorted(lines) {
		t.Fatalf("want %d sorted lines, got:\n%s", len(paths), list)
	}
	for i, path := range paths { // sorted, too
		name, description, ok := strings.Cut(lines[i], "\t")
		if !ok || name+".md" != path || description == "" || strings.Contains(description, "\t") {
			t.Errorf("%s is listed as %q", path, lines[i])
		}
		code, text, errOut := run("show", name)
		if code != 0 || errOut != "" {
			t.Errorf("show %s: code %d, stderr %q", name, code, errOut)
		}
		if want := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# "; !strings.HasPrefix(text, want) {
			t.Errorf("show %s does not start with %q", name, want)
		}
		if n := strings.Count(text, "\n"); n > 150 {
			t.Errorf("%s has %d lines; keep it under 150", name, n)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"-h"}, {"--help"}, {"help"}, {"list", "--help"}, {"show", "-h"}} {
		if code, out, errOut := run(args...); code != 0 || out != usage || errOut != "" {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
	for _, args := range [][]string{{"lst"}, {"--json"}, {"list", "x"}, {"show"}, {"show", "a", "b"}, {"help", "x"}} {
		if code, out, errOut := run(args...); code != 2 || out != "" || !strings.HasSuffix(errOut, usage) {
			t.Errorf("%q: code %d, stdout %q, stderr %q", args, code, out, errOut)
		}
	}
}

func TestUnknownSkill(t *testing.T) {
	for _, name := range []string{"nope", "", "../skills", "adjutant-schedules.md"} {
		code, out, errOut := run("show", name)
		if code != 1 || out != "" || !strings.Contains(errOut, "`adjutant skills list`") {
			t.Errorf("%q: code %d, stdout %q, stderr %q", name, code, out, errOut)
		}
	}
}

func TestParseRefusesIncompleteFrontmatter(t *testing.T) {
	for _, content := range []string{
		"", "# Title\n", "---\nname: a\ndescription: b\n", "---\nname: a\n---\n", "---\nname:\ndescription: b\n---\n",
	} {
		if s, err := parse(content); err == nil {
			t.Errorf("%q: no error, got %+v", content, s)
		}
	}
}

// The rules for starport (#workfort#3939) are in the skill and the bootstrap.
func TestStarportRules(t *testing.T) {
	_, skill, _ := run("show", "adjutant-runtime")
	data, err := os.ReadFile(filepath.Join("..", "..", "bootstrap.md"))
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := string(data)
	if !strings.Contains(bootstrap, "`flow`, `starport`, `scope-browser`, `git`") {
		t.Error("the bootstrap does not list starport with the other CLIs")
	}
	for name, text := range map[string]string{"skill": skill, "bootstrap": bootstrap} {
		for _, want := range []string{
			"`starport`", "own scoped rights", "borrow their identity or credentials",
			"starport install <app-id> --project <id> --json", "operation ID", "actual readiness",
			`Never report "installed"`, "`202 Accepted`",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
	}
}

// Agents find lent browsers through scope-browser, never through a variable that
// was set when they started (#scope#6203).
func TestScopeBrowserRules(t *testing.T) {
	_, skill, _ := run("show", "adjutant-runtime")
	bootstrap, err := os.ReadFile(filepath.Join("..", "..", "bootstrap.md"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"skill": skill, "bootstrap": string(bootstrap)} {
		for _, want := range []string{
			"`scope-browser`", "/run/nexus/remote-devices/endpoints.json", "`NEXUS_REMOTE_DEVICES_FILE`",
			"`NEXUS_DEVICE_BROWSER`", "xit `3`", "xit `2`", "`--endpoint <ip>:<port>`",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
	}
}
