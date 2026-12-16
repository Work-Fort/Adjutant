// SPDX-License-Identifier: Apache-2.0

package workrecord

import (
	"encoding/json"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	hidden = "[redacted]"

	// refreshWait limits reading the credential files again, which can be on a
	// network mount.
	refreshWait = 100 * time.Millisecond

	maxSecretFile = 64 << 10
	// Shorter values are not looked for: they are also ordinary words.
	minSecret = 6
)

// secretName matches names of variables, flags and fields with a secret value.
const secretName = `(?:password|passwd|passphrase|secret|token|credential|api[_-]?key|access[_-]?key|private[_-]?key|auth[_-]?key|signing[_-]?key|encryption[_-]?key)`

// value is what can follow such a name: a word of a shell or of JSON. After a
// quoted part, punctuation ends it; an open quote goes up to the next space.
const (
	quoted = `"(?:[^"\\]|\\.)*"|'[^']*'`
	value  = `(?:(?:` + quoted + `)(?:` + quoted + `|\\.|[^\s"'\\,;)}\]])*` +
		`|(?:\\.|[^\s"'\\])(?:` + quoted + `|\\.|[^\s"'\\])*(?:["'][^\s"';,)}\]]\S*)?` +
		`|["']\S*)`
)

// closing is the end of quotes that began before the name.
var closing = regexp.MustCompile(`^["'](?:[\s;,)}\]]|$)`)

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
	// NAME=x, name: x, "name": "x", --name=x
	{regexp.MustCompile(`(?i)([\w.-]*` + secretName + `[\w.-]*\\?["']?[ \t]*(?::=|=|:)[ \t]*)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(\b\w*(?:KEY|PASS|PWD|PW|CREDENTIALS)=)` + value), "${1}" + hidden},
	{regexp.MustCompile(`(?i)([?&](?:key|sig|signature|auth|code)=)[^&\s"'<>]+`), "${1}" + hidden},
	// --name x
	{regexp.MustCompile(`(?i)((?:^|\s)--?[\w-]*` + secretName + `[\w-]*[ \t]+)` + value), "${1}" + hidden},
	{regexp.MustCompile(`((?:^|\s)(?:-u|-U|--user|--proxy-user)(?:[ \t]*=?[ \t]*))(?:"[^"\n]*:[^"\n]*"|'[^'\n]*:[^'\n]*'|[^\s:"']+:\S+)`), "${1}" + hidden},
	{regexp.MustCompile(`(\bsshpass[ \t]+-p[ \t]*)` + value), "${1}" + hidden},
	// Known formats.
	{regexp.MustCompile(`(?:sfk|hvk|flk)_[A-Za-z0-9_-]{4,}`), hidden},
	{regexp.MustCompile(`(?:gh[a-z]_|github_pat_|glpat-|npm_|xox[a-z]-)[A-Za-z0-9_-]{10,}`), hidden},
	{regexp.MustCompile(`(^|[^A-Za-z0-9])sk-[A-Za-z0-9_-]{6,}`), "${1}" + hidden},
	{regexp.MustCompile(`(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{12,}`), hidden},
	{regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}|ya29\.[A-Za-z0-9._-]{10,}|GOCSPX-[A-Za-z0-9_-]{10,}|1//0[A-Za-z0-9_-]{20,}`), hidden},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]{5,}(?:\.[A-Za-z0-9_-]*)+`), hidden},
}

func hideFormats(s string) string {
	for _, f := range formats {
		s = f.re.ReplaceAllStringFunc(s, func(match string) string {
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

// refresh reads the environment and the credential files again, for at most
// limit. A read that takes longer goes on in the background.
func (s *secrets) refresh(limit time.Duration) {
	if !s.reading.TryLock() {
		return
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
			if info, err := os.Stat(v); err == nil {
				if info.Mode().IsRegular() {
					files = append(files, v)
				}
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

// fromFile returns the secrets in a credential file: the secret fields of JSON,
// or else every line.
func fromFile(path string) []string {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSecretFile {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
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
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	off := max(info.Size()-maxOutputBytes, 0)
	data, _ := io.ReadAll(io.NewSectionReader(f, off, maxOutputBytes))
	if off == 0 {
		return string(data)
	}
	return dropLine(string(data))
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
