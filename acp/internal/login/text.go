// SPDX-License-Identifier: Apache-2.0

package login

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

const (
	maxOutput  = 64 << 10
	maxLink    = 4096
	maxAnswer  = 8 << 10
	maxResult  = 1 << 20
	linkPrefix = "https://"
)

// Terminal codes: OSC strings, CSI sequences and two-character escapes.
var ansiRE = regexp.MustCompile(`\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|\[[0-?]*[ -/]*[@-~]|[@-Z\\^_])`)

var linkRE = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)

func stripANSI(b []byte) string { return ansiRE.ReplaceAllString(string(b), "") }

// findLink returns the first link in text that is complete: followed by a
// character that cannot be part of it.
func findLink(text string) (string, bool) {
	loc := linkRE.FindStringIndex(text)
	if loc == nil || loc[1] >= len(text) {
		return "", false
	}
	return text[loc[0]:loc[1]], true
}

// findCode returns the code (group 1 of re) once it is complete: followed by
// another character.
func findCode(text string, re *regexp.Regexp) (string, bool) {
	m := re.FindStringSubmatchIndex(text)
	if m == nil || m[3] >= len(text) {
		return "", false
	}
	return text[m[2]:m[3]], true
}

// validLink accepts https links without user info, up to 4096 characters, on
// one of the hosts or their subdomains.
func validLink(link string, hosts []string) bool {
	if len(link) > maxLink || !strings.HasPrefix(strings.ToLower(link), linkPrefix) {
		return false
	}
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	for _, ok := range hosts {
		if h == ok || strings.HasSuffix(h, "."+ok) {
			return true
		}
	}
	return false
}

// cleanAnswer trims the answer and checks it: one line, not empty, at most
// 8 KiB, no control characters.
func cleanAnswer(a string) (string, bool) {
	a = strings.TrimSpace(a)
	if a == "" || len(a) > maxAnswer {
		return "", false
	}
	for _, r := range a {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return a, true
}
