// SPDX-License-Identifier: Apache-2.0

package network

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// replacer removes the proxy's address and password; nil without a proxy file.
var replacer atomic.Pointer[strings.Replacer]

func hide(proxies ...string) {
	var forms []string
	for _, p := range proxies {
		forms = append(forms, secretForms(p)...)
	}
	// Longest first: the replacer tries them in this order.
	slices.SortFunc(forms, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, form := range forms {
		pairs = append(pairs, form, "[proxy]")
	}
	replacer.Store(strings.NewReplacer(pairs...))
}

// Redact removes the address and password of the proxy that Setup read from s.
func Redact(s string) string {
	if r := replacer.Load(); r != nil {
		return r.Replace(s)
	}
	return s
}

// maxLine is how much of an unfinished line a LineWriter holds back.
const maxLine = 64 << 10

// LineWriter passes whole lines on to another writer through Redact.
type LineWriter struct {
	w   io.Writer
	mu  sync.Mutex
	buf []byte
}

// RedactLines returns a LineWriter for the output of a program or logger.
func RedactLines(w io.Writer) *LineWriter { return &LineWriter{w: w} }

// Write never fails, so that a program is not stopped by a closed log.
func (l *LineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	end := bytes.LastIndexByte(l.buf, '\n') + 1
	if end == 0 && len(l.buf) > maxLine {
		end = len(l.buf)
	}
	l.flush(end)
	return len(p), nil
}

// Flush writes an unfinished last line.
func (l *LineWriter) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flush(len(l.buf))
}

func (l *LineWriter) flush(end int) {
	if end > 0 {
		_, _ = io.WriteString(l.w, Redact(string(l.buf[:end])))
		l.buf = append(l.buf[:0], l.buf[end:]...)
	}
}

// Active reports whether Setup read a proxy file, so that there is something to
// keep out of logs.
func Active() bool { return replacer.Load() != nil }
