// SPDX-License-Identifier: Apache-2.0

package replay

import "regexp"

// Redaction placeholders.
const (
	redactedURL  = "<url>"
	redactedAddr = "<addr>"
	redactedHost = "<host>"
)

var (
	urlRe = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	// lookup <host>[:port] in DNS errors, and "on <resolver>" after it.
	lookupRe = regexp.MustCompile(`\blookup\s+[^\s:]+(:\d+)?`)
	// [v6]:port, then bare IPv6 (at least two colons between hex groups).
	ipv6BracketRe = regexp.MustCompile(`\[[0-9A-Fa-f:.%a-zA-Z]*:[0-9A-Fa-f:.%a-zA-Z]*\](:\d+)?`)
	ipv6Re        = regexp.MustCompile(`(?i)(?:\b|::)(?:[0-9a-f]{1,4}:){2,7}[0-9a-f]{0,4}(?:%[0-9a-z]+)?(?:\b|::)|::(?:[0-9a-f]{1,4}:)*[0-9a-f]{1,4}\b`)
	ipv4Re        = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	// host.name:port and name:port as in net.OpError ("dial tcp host:443").
	hostPortRe = regexp.MustCompile(`\b[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*:\d{1,5}\b`)
	// dotted host names of two or more labels ending in a letter label.
	hostRe = regexp.MustCompile(`\b(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z][A-Za-z0-9-]*[A-Za-z0-9]\b`)
)

// SanitizeError removes endpoint details from an error message before it is
// written to results: URLs, IPv4 and IPv6 addresses (with ports), host:port
// pairs, DNS lookup targets and dotted host names. The error class (for
// example "connection refused" or "no such host") stays readable.
func SanitizeError(msg string) string {
	msg = urlRe.ReplaceAllString(msg, redactedURL)
	msg = lookupRe.ReplaceAllString(msg, "lookup "+redactedHost)
	msg = ipv6BracketRe.ReplaceAllString(msg, redactedAddr)
	msg = ipv4Re.ReplaceAllString(msg, redactedAddr)
	msg = ipv6Re.ReplaceAllString(msg, redactedAddr)
	msg = hostPortRe.ReplaceAllString(msg, redactedAddr)
	msg = hostRe.ReplaceAllString(msg, redactedHost)
	return msg
}
