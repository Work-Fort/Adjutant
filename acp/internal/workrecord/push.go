// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// defaultLookupWait limits a look at the local repository.
const defaultLookupWait = 250 * time.Millisecond

// refLine is git's line about one branch, for example
// " ! [rejected]  a -> b (fetch first)" or "   1234567..89abcde  a -> b".
var refLine = regexp.MustCompile(`^\s*([+*=!-])?\s*(\[[^\]]+\]|[0-9a-f]{4,64}\.{2,3}([0-9a-f]{4,64}))\s+(\S+)(?:\s+->\s+(\S+))?(?:\s+\(.*\))?\s*$`)

// porcelainLine is the same of `git push --porcelain`.
var porcelainLine = regexp.MustCompile(`^([ +*=!-]) (\S+):(\S+) (\[[^\]]+\]|[0-9a-f]{4,64}\.{2,3}([0-9a-f]{4,64}))(?: \(.*\))?\s*$`)

// pushedRef is a branch or tag in git's answer.
type pushedRef struct {
	src, dst, commit string
	refused          bool
}

// pushOutput is what git printed about a push.
type pushOutput struct {
	refs     []pushedRef
	upToDate bool
	refused  bool
	failed   bool     // git printed an error of its own
	errors   []string // git's own lines about what went wrong, and the server's
}

// readPushOutput finds git's lines in a filtered output. There is one element
// for each remote that git named, or a single one.
func readPushOutput(output string) []pushOutput {
	out := []pushOutput{{}}
	named, fetching := 0, false
	for _, line := range strings.Split(output, "\n") {
		p := &out[len(out)-1]
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "From "):
			fetching = true
		case strings.HasPrefix(line, "To "):
			fetching = false
			if named++; named > 1 {
				out = append(out, pushOutput{})
			}
		case trimmed == "Everything up-to-date":
			p.upToDate = true
		case strings.HasPrefix(trimmed, "error:"), strings.HasPrefix(trimmed, "fatal:"):
			p.refused = p.refused || strings.HasPrefix(trimmed, "error: failed to push some refs")
			p.failed = true
			p.errors = append(p.errors, trimmed)
		case strings.HasPrefix(trimmed, "remote:"):
			// Servers also print what went well, so these lines alone say
			// nothing about the result.
			if strings.TrimSpace(strings.TrimPrefix(trimmed, "remote:")) != "" {
				p.errors = append(p.errors, trimmed)
			}
		case fetching:
		default:
			var r pushedRef
			flag := ""
			if m := refLine.FindStringSubmatch(line); m != nil {
				flag, r = m[1], pushedRef{src: m[4], dst: m[5], commit: m[3]}
			} else if m := porcelainLine.FindStringSubmatch(line); m != nil {
				flag, r = m[1], pushedRef{src: m[2], dst: m[3], commit: m[5]}
			} else {
				continue
			}
			if r.dst == "" { // a deleted branch has one name
				r.src, r.dst = "", r.src
			}
			if flag == "!" {
				r.refused, r.commit = true, ""
				p.refused = true
				p.errors = append(p.errors, trimmed)
			}
			p.refs = append(p.refs, r)
		}
	}
	return out
}

// errorLines returns the lines to print: git's own, and some of the server's.
func (p pushOutput) errorLines() []string {
	var out []string
	git, remote := 0, 0
	for _, l := range p.errors {
		count, limit := &git, 4
		if strings.HasPrefix(l, "remote:") {
			count, limit = &remote, 5
		}
		if *count++; *count <= limit {
			out = append(out, "git: "+cutChars(l, maxGitLineChars))
		}
	}
	return out
}

type pushEntry struct {
	lines []string
	// explains means that the entry says why the whole command failed.
	explains bool
}

// findPushes returns the pushes in a command, without secrets in their names.
func (r *Recorder) findPushes(text string) []push {
	if !strings.Contains(text, "push") || len(text) > maxCommandBytes {
		return nil
	}
	// Parsed before the filter, which can remove quotes. Names are filtered
	// when they are printed, and here if the filter needs their surroundings.
	pushes := parsePushes(text, 0)
	if filtered := parsePushes(r.filter(text), 0); len(filtered) == len(pushes) {
		for i := range filtered {
			filtered[i].dir, filtered[i].sure = pushes[i].dir, pushes[i].sure
		}
		return filtered
	}
	for i := range pushes {
		pushes[i].remote, pushes[i].refs = "", []string{"unknown"}
	}
	return pushes
}

func (r *Recorder) describePushes(pushes []push, res Result) []pushEntry {
	if len(pushes) == 0 {
		return nil
	}
	outputs := readPushOutput(r.filter(Tail(res.Output)))
	matched := len(outputs) == len(pushes)
	if len(pushes) == 1 && !matched { // the push reached several remotes
		all := pushOutput{}
		for _, o := range outputs {
			all.refs = append(all.refs, o.refs...)
			all.errors = append(all.errors, o.errors...)
			all.upToDate = all.upToDate || o.upToDate
			all.refused = all.refused || o.refused
			all.failed = all.failed || o.failed
		}
		outputs, matched = []pushOutput{all}, true
	}
	var entries []pushEntry
	for i, p := range pushes {
		if matched {
			entries = append(entries, r.describePush(p, outputs[i], res))
			continue
		}
		entries = append(entries, pushEntry{lines: []string{"git push, result unknown (one of several in a command): " + r.describeTarget(p, r.commitOf(p))}})
	}
	if !matched {
		last := &entries[len(entries)-1]
		for _, o := range outputs {
			if o.refused {
				last.lines = append(last.lines, o.errorLines()...)
			}
		}
		last.lines = last.lines[:min(len(last.lines), 10)]
	}
	return entries
}

func (r *Recorder) describePush(p push, out pushOutput, res Result) pushEntry {
	accepted := 0
	var names []string
	commit := ""
	for _, ref := range out.refs {
		name := shortRef(ref.dst)
		if src := shortRef(ref.src); src != "" && src != "HEAD" && src != name {
			name = src + " -> " + name
		}
		names = append(names, name)
		if !ref.refused {
			accepted++
		}
		if commit == "" {
			commit = ref.commit
		}
	}
	if len(names) > 3 {
		names = append(names[:3], "...")
	}

	state, explains, withErrors := "", false, false
	switch {
	case out.refused && accepted > 0:
		state, explains, withErrors = "partly refused", true, true
	case out.refused:
		state, explains, withErrors = "refused", true, true
	case accepted > 0:
		state = "accepted"
	case out.upToDate:
		state = "accepted (nothing new)"
	case out.failed:
		state, withErrors = "failed or not reached", true
	case p.sure && res.Exit != nil && *res.Exit == 0 && len(out.errors) > 0:
		state = "accepted (exit code 0)" // for example git push -q, which prints only the server's lines
	case p.sure && res.Exit != nil && *res.Exit == 0:
		state = "accepted (exit code 0, no output from git)"
	default:
		state = "result unknown (no answer from git in the output)"
		// The server's lines can explain a failed command.
		withErrors = res.Exit != nil && *res.Exit != 0
	}
	if p.dryRun {
		state += " (only a dry run)"
	}

	if commit == "" {
		if accepted > 0 && !out.refused && len(out.refs) == 1 {
			// git has just updated its copy of the remote branch.
			commit = r.lookup(p.dir, "refs/remotes/"+remoteName(p)+"/"+shortRef(out.refs[0].dst))
		}
		if commit == "" {
			q := p
			if len(out.refs) > 0 && out.refs[0].src != "" {
				q.refs = []string{out.refs[0].src}
			}
			commit = r.commitOf(q)
		}
	}
	target := "branch " + strings.Join(names, ", ") + ", commit " + orUnknown(commit)
	if len(names) == 0 {
		target = r.describeTarget(p, commit)
	}
	lines := []string{"git push " + state + ": " + cutChars(target, maxGitLineChars)}
	if withErrors {
		lines = append(lines, out.errorLines()...)
	}
	return pushEntry{lines: lines, explains: explains}
}

// describeTarget names the branch from the command line.
func (r *Recorder) describeTarget(p push, commit string) string {
	var names []string
	for _, ref := range p.refs {
		if _, dst, ok := strings.Cut(ref, ":"); ok && dst != "" {
			ref = dst
		}
		names = append(names, shortRef(strings.TrimLeft(ref, "+:")))
	}
	if len(names) > 3 {
		names = append(names[:3], "...")
	}
	name := strings.Join(names, ", ")
	if name == "" || name == "HEAD" {
		name = "the current one"
	}
	return cutChars(r.filter("branch "+name+", commit "+orUnknown(commit)), maxGitLineChars)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func shortRef(s string) string {
	for _, prefix := range []string{"refs/heads/", "refs/tags/"} {
		s = strings.TrimPrefix(s, prefix)
	}
	return s
}

func remoteName(p push) string {
	if p.remote == "" {
		return "origin"
	}
	return p.remote
}

// commitOf returns the commit that the local repository has for the source of
// the push now.
func (r *Recorder) commitOf(p push) string {
	src := "HEAD"
	if len(p.refs) > 1 {
		return ""
	}
	if len(p.refs) == 1 {
		src, _, _ = strings.Cut(strings.TrimLeft(p.refs[0], "+"), ":")
	}
	return r.lookup(p.dir, src)
}

var (
	plainRef = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./@#+-]*$`)
	commitID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)
)

// lookup asks git for the commit of a local ref; "" if it is not known.
func (r *Recorder) lookup(dir, ref string) string {
	if dir == unknownDir || r.opts.Workspace == "" || !plainRef.MatchString(ref) {
		return ""
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(r.opts.Workspace, dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.lookupWait)
	defer cancel()
	cmd := spawn.Tool(ctx, "git", []string{"rev-parse", "--verify", "--quiet", "--short", ref + "^{commit}"}, spawn.Options{
		Dir: dir,
		Env: []string{"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1"},
	})
	cmd.WaitDelay = 50 * time.Millisecond
	out, err := cmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || !commitID.MatchString(id) {
		return ""
	}
	return id
}
