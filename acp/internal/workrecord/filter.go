// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Work-Fort/Adjutant/acp/internal/toolfs"
)

const (
	hidden = "[redacted]"

	// refreshWait limits reading the credential files again, which can be on a
	// network mount.
	refreshWait = 100 * time.Millisecond
	// splitRefreshWait is the least limit after the privilege drop.
	splitRefreshWait = 2 * time.Second

	maxSecretFile = 64 << 10
	// Shorter values are not looked for: they are also ordinary words.
	minSecret = 6
)

// secretName matches names of variables, flags and fields with a secret value.
const secretName = `(?:password|passwd|passphrase|secret|token|credential|api[ _-]?key|access[ _-]?key|private[ _-]?key|auth[ _-]?key|signing[ _-]?key|encryption[ _-]?key)`

// value is what can follow such a name: a word of a shell or of JSON. After a
// quoted part, punctuation ends it; an open quote goes up to the next space.
const (
	quoted = `"(?:[^"\\]|\\.)*"|'[^']*'`
	value  = "(?:`[^`\n]+`|" + `(?:` + quoted + `)(?:` + quoted + `|\\.|[^\s"'\\,;)}\]])*` +
		`|(?:\\.|[^\s"'\\])(?:` + quoted + `|\\.|[^\s"'\\])*(?:["'][^\s"';,)}\]]\S*)?` +
		`|["']\S*)`
	// markup is what Markdown or HTML can put around a name or a value.
	markup = `(?:[*_~]|</?[a-z]+>)*`
	// part is a piece of one shell command, up to a pipe or the next command.
	part = `(?:` + quoted + `|\\(?:.|\n)|[^\n;&|])`
	// readsSecret are options of commands that read a secret from stdin.
	readsSecret = `--(?:password-stdin|with-token|token-stdin|passphrase-fd|pass-stdin)\b`
)

// closing is the end of quotes that began before the name.
var closing = regexp.MustCompile("^[\"'`]" + `(?:[\s;,)}\]]|$)`)

// option is "--name x".
var option = regexp.MustCompile(`(?i)((?:^|\s)--?[\w-]*` + secretName + `[\w-]*[ \t]+)` + value)

// readsStdin finds readsSecret in a match of option.
var readsStdin = regexp.MustCompile(`^\s*` + readsSecret + `[ \t]+\S+$`)

// Patterns of secrets whose value is not known, applied in this order.
var formats = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [^\n-]+-----.*?(?:-----END [^\n-]+-----|\z)`), hidden},
	{regexp.MustCompile(`[A-Za-z0-9+/=\s]*-----END [^\n-]+-----`), hidden}, // its start is missing
	// User name and password in URLs, also with an unescaped "/" or "@".
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/"'<>]*@`), "${1}" + hidden + "@"},
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/"'<>@]*:[^\s"'<>]*@`), "${1}" + hidden + "@"},
	// Headers: everything up to the end of the line or the closing quote.
	{regexp.MustCompile(`(?i)((?:authorization|cookie|[a-z0-9-]*(?:api-key|apikey|auth-token|access-token|private-token|auth-key|secret|password)[a-z0-9-]*)\\?["']?[ \t]*:[ \t]*\\?["']?)[^\s"'][^\n"']*`), "${1}" + hidden},
	{regexp.MustCompile(`(?i)\b(bearer[ \t]+)[A-Za-z0-9._~+/=-]{6,}`), "${1}" + hidden},
	{regexp.MustCompile(`(?i)\b(basic[ \t]+)[A-Za-z0-9+/=_-]{16,}`), "${1}" + hidden},
	// NAME=x, name: x, "name": "x", --name=x, **name:** x, `name`: `x`
	{regexp.MustCompile(`(?i)([\w.-]*` + secretName + "[\\w.-]*(?:\\\\?[\"'`]|[*_~]|</?[a-z]+>)*" + `[ \t]*(?::=|=|:)` + markup + `[ \t]*` + markup + `)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(\b\w*(?:KEY|PASS|PWD|PW|CREDENTIALS)=)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(?i)([?&](?:amp;)?(?:[\w.%-]*(?:key|signature|token|secret)|sig|auth|code)=)[^&\s"'<>]+`), "${1}" + hidden},
	// What a command reads as a secret: echo x | docker login --password-stdin
	{regexp.MustCompile(`(\b(?:echo|printf)[ \t]+(?:-[neE]+[ \t]+)*)` + part + `+(\|(?:` + part + `|\|)*` + readsSecret + `)`), "${1}" + hidden + " ${2}"},
	{regexp.MustCompile(`(` + readsSecret + part + `*?<<<[ \t]*)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(` + readsSecret + part + `*?<[ \t]*<\([ \t]*(?:echo|printf)[ \t]+)[^\n)]+`), "${1}" + hidden},
	{regexp.MustCompile(`(<<<[ \t]*)` + value + `(` + part + `*` + readsSecret + `)`), "${1}" + hidden + "${2}"},
	{regexp.MustCompile(`(` + readsSecret + `(?:[^\n]*[^<\n])?<<-?[ \t]*["']?\w+[^\n]*\n)[^\n]+`), "${1}" + hidden},
	// --name x
	{option, "${1}" + hidden},
	{regexp.MustCompile(`((?:^|\s)(?:-u|-U|--user|--proxy-user)(?:[ \t]*=?[ \t]*))(?:"[^"\n]*:[^"\n]*"|'[^'\n]*:[^'\n]*'|[^\s:"']+:\S+)`), "${1}" + hidden},
	{regexp.MustCompile(`(\bsshpass[ \t]+-p[ \t]*)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(\b(?:(?:docker|podman|buildah|skopeo|nerdctl|helm|oras|az)\b` + part + `*?\slogin|mongo\w*)\b` + part + `*?\s-p(?:[ \t]+|=)?)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(\b(?:mysql|mariadb)[\w-]*\b` + part + `*?\s-p)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(\b(?:redis|valkey|keydb)-cli\b` + part + `*?\s(?:-a|--pass)(?:[ \t]+|=)?)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(?i)(\b(?:(?:config|configure)[ \t]+set|git[ \t]+config)(?:[ \t]+--?[\w=-]+)*[ \t]+[^\s"']*` + secretName + `[^\s"']*[ \t]+)` + value), "${1}" + hidden},
	// Known formats.
	{regexp.MustCompile(`(hooks\.slack(?:-gov)?\.com/(?:services|workflows|triggers)/|discord(?:app)?\.com/api/webhooks/|api\.telegram\.org/(?:file/)?bot)` + "[^\\s\"'`<>)|]+"), "${1}" + hidden},
	{regexp.MustCompile(`(?:sfk|hvk|flk)_[A-Za-z0-9_-]{4,}`), hidden},
	{regexp.MustCompile(`(?:gh[a-z]_|github_pat_|glpat-|npm_|xox[a-z]-)[A-Za-z0-9_-]{10,}`), hidden},
	{regexp.MustCompile(`(^|[^A-Za-z0-9])sk-[A-Za-z0-9_-]{6,}`), "${1}" + hidden},
	{regexp.MustCompile(`(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{12,}`), hidden},
	{regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}|ya29\.[A-Za-z0-9._-]{10,}|GOCSPX-[A-Za-z0-9_-]{10,}|1//0[A-Za-z0-9_-]{20,}`), hidden},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}(?:\.[A-Za-z0-9_-]*)+`), hidden},
}

func hideFormats(s string) string {
	s = hideInTables(hideInProse(s))
	for _, f := range formats {
		s = f.re.ReplaceAllStringFunc(s, func(match string) string {
			if f.re == option && readsStdin.MatchString(match) {
				return match // the next word is not its value
			}
			with := f.re.ReplaceAllString(match, f.with)
			// Hidden before: what follows the quote is not part of the value.
			if rest, ok := strings.CutPrefix(match, with); ok && closing.MatchString(rest) {
				return match
			}
			return with
		})
	}
	return s
}

// verb is a word between a name and its value.
const verb = `is|was|are|be|been|equals|now|currently|still|set|reset|changed|updated|rotated|to`

// inProse finds a name and the word that a sentence gives as its value:
// "the password is x", "password `x`", "token for CI: x", also on the next line
// or in a code block. The word is only hidden if it looks like a secret.
var inProse = regexp.MustCompile(`(?i)(?:^|[^\w/.-])([\w-]*` + secretName + `[\w-]*)` +
	"[\"'`*_~):\\]]*(?:(?:[ \\t]+[a-z'()-]+[,:]?){0,5}?[ \\t]*" +
	"(?:\\b(?:" + verb + ")(?:[ \\t]+(?:" + verb + "))*\\b[ \\t]*[:=]?|:=|[:=,/–—→]|-+>?))?" +
	"(?:[ \\t*_~(\\[]|</?[a-z]+>)*(?:\\n\\s*(?:```[a-z]*\\s+|[-*>][ \\t]+)?)?" +
	"(`[^`\\n]+`|\"[^\"\\n]+\"|'[^'\\n]+'|[^\\s\"'`<>|]+)")

// beforeName finds "x is the password".
var beforeName = regexp.MustCompile("(?i)([^\\s\"'`<>|*]{12,})[\"'`*_]*[ \\t]+(?:is|was|as)[ \\t]+(?:(?:the|a|my|your|our|its|new)[ \\t]+){0,2}[\"'`*_]*[\\w-]*" + secretName)

func hideInProse(s string) string {
	s = beforeName.ReplaceAllStringFunc(s, func(match string) string {
		word := beforeName.FindStringSubmatch(match)[1]
		if !looksSecret(word, 12) {
			return match
		}
		return hidden + match[len(word):]
	})
	var out strings.Builder
	for {
		m := inProse.FindStringSubmatchIndex(s)
		if m == nil {
			return out.String() + s
		}
		word := strings.TrimRight(strings.Trim(s[m[4]:m[5]], "\"'`"), ".,;:)]*")
		if m[4] == m[3] || !looksSecret(word, 12) {
			// The word itself can be the name that the value belongs to.
			out.WriteString(s[:m[3]])
			s = s[m[3]:]
			continue
		}
		start := m[4] + strings.Index(s[m[4]:m[5]], word)
		out.WriteString(s[:start] + hidden)
		s = s[start+len(word):]
	}
}

// mixed is a run of letters and digits as they are in a key.
var mixed = regexp.MustCompile(`[A-Za-z0-9]{8,}`)

// looksSecret tells whether a word has letters and digits and at least n
// characters, and is not a path or a file name.
func looksSecret(word string, n int) bool {
	both := func(s string) bool {
		return strings.ContainsAny(s, "0123456789") && strings.IndexFunc(s, unicode.IsLetter) >= 0
	}
	if len(word) < n || !both(word) || strings.ContainsAny(word, " \t") {
		return false
	}
	return !strings.ContainsAny(word, "/.") || slices.ContainsFunc(mixed.FindAllString(word, -1), both)
}

// secretCell is a cell of a Markdown table that names a secret.
var secretCell = regexp.MustCompile(`(?i)^(?:[\w-]+ ){0,3}[\w-]*` + secretName + `[\w-]*(?: [\w()-]+){0,2}:?$`)

// hideInTables hides the cells of Markdown tables that have a secret's name
// before them or at the top of their column.
func hideInTables(s string) string {
	if !strings.Contains(s, "|") {
		return s
	}
	var head []bool // the columns with a secret; nil outside of a table
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			head = nil
			continue
		}
		cells := strings.Split(line, "|")
		first := head == nil
		if first {
			head = make([]bool, len(cells))
		}
		named := false
		for j, cell := range cells {
			text := strings.Trim(cell, " *_~`\"'")
			switch {
			case secretCell.MatchString(text):
				named = true
				head[min(j, len(head)-1)] = head[min(j, len(head)-1)] || first
			case (named || j < len(head) && head[j]) && looksSecret(text, minSecret):
				cells[j] = strings.Replace(cell, text, hidden, 1)
			}
		}
		lines[i] = strings.Join(cells, "|")
	}
	return strings.Join(lines, "\n")
}

// escapes are terminal codes: CSI, OSC and other strings, and short ones.
var escapes = regexp.MustCompile("(?s)(?:\x1b\\[|\u009b)[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|\x1b[PX^_].*?\x1b\\\\|\x1b[ -/]*[0-~]")

// clean removes terminal codes, control characters and invisible ones, which
// could also hide a secret from the filter. Line ends become "\n".
func clean(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = escapes.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(c rune) rune {
		switch {
		case c == '\n', c == '\r', c == ' ', c == ' ', c == '\v', c == '\f', c == '\u0085':
			return '\n'
		case c == '\t':
			return ' '
		case unicode.IsControl(c), unicode.Is(unicode.Cf, c):
			return -1
		}
		return c
	}, s)
}

// secrets holds the secrets the runner knows, also values that were replaced in
// the meantime.
type secrets struct {
	reading sync.Mutex // held while files are read

	mu       sync.Mutex
	read     time.Time // when the files were last read
	files    []string
	known    map[string]bool
	replacer *strings.Replacer // nil if it must be built again
}

func (s *secrets) add(values, files []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range files {
		if f != "" && !slices.Contains(s.files, f) {
			s.files = append(s.files, f)
		}
	}
	s.learn(values)
}

func (s *secrets) learn(values []string) {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if len(v) < minSecret || s.known[v] || trivial(v) {
			continue
		}
		if s.known == nil {
			s.known = map[string]bool{}
		}
		s.known[v] = true
		s.replacer = nil
	}
}

// trivial tells that a value is a setting, such as a token limit.
func trivial(v string) bool {
	return len(v) < 10 && strings.Trim(v, "0123456789") == "" || strings.EqualFold(v, "bearer")
}

func (s *secrets) hide(text string) string {
	s.mu.Lock()
	if s.replacer == nil {
		var all []string
		for v := range s.known {
			all = append(all, v)
			for _, e := range []string{url.QueryEscape(v), url.PathEscape(v)} {
				if e != v {
					all = append(all, e)
				}
			}
		}
		// Longest first: the replacer tries them in this order.
		slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
		var pairs []string
		for _, v := range all {
			pairs = append(pairs, v, hidden)
		}
		s.replacer = strings.NewReplacer(pairs...)
	}
	replacer := s.replacer
	s.mu.Unlock()
	return replacer.Replace(text)
}

// refreshAfter is refresh, unless the last one was less than age ago.
func (s *secrets) refreshAfter(age time.Duration) {
	s.mu.Lock()
	recent := time.Since(s.read) < age
	s.mu.Unlock()
	if !recent {
		s.refresh(refreshWait)
	}
}

// refresh reads the environment and the credential files again, for at most
// limit. A read that takes longer goes on in the background.
func (s *secrets) refresh(limit time.Duration) {
	if !s.reading.TryLock() {
		return
	}
	if toolfs.Split() {
		limit = max(limit, splitRefreshWait) // each sign-in file takes a process
	}
	done := make(chan struct{})
	go func() {
		defer func() {
			_ = recover()
			s.reading.Unlock()
			close(done)
		}()
		s.mu.Lock()
		files := slices.Clone(s.files)
		s.mu.Unlock()
		values, more := fromEnviron(os.Environ())
		for _, f := range append(files, more...) {
			values = append(values, fromFile(f)...)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.learn(values)
		s.read = time.Now()
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

var secretVariable = regexp.MustCompile(`(?i)KEY|TOKEN|SECRET|PASSW|CREDENTIAL`)

// fromEnviron returns the secrets in variables, and the files they name.
func fromEnviron(environ []string) (values, files []string) {
	for _, kv := range environ {
		name, v, _ := strings.Cut(kv, "=")
		values = append(values, urlPassword(v)...)
		switch {
		case !secretVariable.MatchString(name):
		case strings.HasPrefix(v, "/"):
			info, err := os.Stat(v)
			if err == nil {
				if info.Mode().IsRegular() {
					files = append(files, v)
				}
				continue
			}
			if errors.Is(err, fs.ErrPermission) && toolfs.Split() {
				files = append(files, v) // perhaps the tool user's
				continue
			}
			if !strings.HasSuffix(name, "_FILE") && !strings.HasSuffix(name, "_DIR") {
				values = append(values, v)
			}
		default:
			values = append(values, v)
		}
	}
	return values, files
}

func urlPassword(s string) []string {
	if !strings.Contains(s, "://") || !strings.Contains(s, "@") {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.User == nil {
		return nil
	}
	if password, ok := u.User.Password(); ok {
		return []string{password}
	}
	return []string{u.User.Username()} // a token without a password
}

// secretFile reads a credential file. After the privilege drop, the ones the
// runner may not read (the provider sign-ins) are read as the tool user, so that
// they are still filtered.
func secretFile(path string) ([]byte, bool) {
	info, err := os.Stat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > maxSecretFile {
			return nil, false
		}
		var data []byte
		if data, err = os.ReadFile(path); err == nil {
			return data, true
		}
	}
	if !errors.Is(err, fs.ErrPermission) || !toolfs.Split() {
		return nil, false
	}
	data, err := toolfs.ReadFile(path)
	return data, err == nil && len(data) <= maxSecretFile
}

// fromFile returns the secrets in a credential file: the secret fields of JSON,
// or else every line.
func fromFile(path string) []string {
	data, ok := secretFile(path)
	if !ok {
		return nil
	}
	var doc any
	if json.Unmarshal(data, &doc) == nil {
		switch doc.(type) {
		case map[string]any, []any:
			return fromJSON("", doc)
		}
	}
	var values []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "-----") || line == "" {
			continue
		}
		values = append(values, strings.Trim(line, `"'`))
		values = append(values, urlPassword(line)...)
		if _, v, ok := strings.Cut(line, "="); ok {
			values = append(values, strings.Trim(v, `"'`))
		}
	}
	return values
}

func fromJSON(name string, v any) (values []string) {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			values = append(values, fromJSON(k, e)...)
		}
	case []any:
		for _, e := range v {
			values = append(values, fromJSON(name, e)...)
		}
	case string:
		if secretVariable.MatchString(name) {
			values = append(values, v)
		}
	}
	return values
}

// ReadTail returns the end of a command's output file, or "" if there is none.
func ReadTail(path string) string {
	// The file is a tool's: read it as the tool user.
	tail, err := toolfs.ReadTail(path, maxOutputBytes)
	if err != nil {
		return ""
	}
	if !tail.Cut {
		return string(tail.Data)
	}
	return dropLine(string(tail.Data))
}

// Tail returns the end of a command's output.
func Tail(s string) string {
	if len(s) <= maxOutputBytes {
		return s
	}
	return dropLine(s[len(s)-maxOutputBytes:])
}

// dropLine drops the first line, which is not complete, so that no part of a
// secret is left in it.
func dropLine(s string) string {
	_, rest, _ := strings.Cut(s, "\n")
	return rest
}
