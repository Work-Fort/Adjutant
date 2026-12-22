// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

var (
	// [#channel#seq] / [#channel/seq] (sharkfin watch --format line)
	burstChannelSeq = regexp.MustCompile(`\[#([A-Za-z0-9._-]+)[#/]\d+\]`)
	// [dm:channel#seq]
	burstDMSeq = regexp.MustCompile(`\[(dm:[A-Za-z0-9._:-]+?)[#/]\d+\]`)
	// legacy: [id=N] #channel sender (...)
	burstLegacy = regexp.MustCompile(`\[id=\d+\] #([A-Za-z0-9._-]+) `)
)

// ChannelFromBurst returns the channel of the most recent message in a
// sharkfin watch burst ("" when none can be identified). DM channels are
// returned with their "dm:" prefix stripped.
func ChannelFromBurst(burst string) string {
	best, bestPos := "", -1
	for _, re := range []*regexp.Regexp{burstChannelSeq, burstDMSeq, burstLegacy} {
		for _, m := range re.FindAllStringSubmatchIndex(burst, -1) {
			if m[0] > bestPos {
				bestPos = m[0]
				best = burst[m[2]:m[3]]
			}
		}
	}
	return strings.TrimPrefix(best, "dm:")
}

// SendMessage posts text to channel via `sharkfin send` (text on stdin).
func SendMessage(ctx context.Context, sharkfinBin, channel, text string) error {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := spawn.Runner(sendCtx, sharkfinBin, nil, "send", channel)
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s send %s: %w (%s)", sharkfinBin, channel, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Notifier rate-limits operational notices (such as provider quota
// exhaustion) to at most one per channel per Cooldown, so a persistent quota
// outage does not flood Sharkfin.
type Notifier struct {
	SharkfinBin string
	Cooldown    time.Duration
	Send        func(ctx context.Context, bin, channel, text string) error
	Now         func() time.Time

	mu   sync.Mutex
	last map[string]time.Time
}

// Notify posts text to channel unless a notice went there within Cooldown.
// It reports whether a message was sent.
func (n *Notifier) Notify(ctx context.Context, channel, text string) (bool, error) {
	if channel == "" {
		return false, nil
	}
	now := time.Now
	if n.Now != nil {
		now = n.Now
	}
	n.mu.Lock()
	if n.last == nil {
		n.last = make(map[string]time.Time)
	}
	if t, ok := n.last[channel]; ok && n.Cooldown > 0 && now().Sub(t) < n.Cooldown {
		n.mu.Unlock()
		return false, nil
	}
	n.last[channel] = now()
	n.mu.Unlock()
	send := n.Send
	if send == nil {
		send = SendMessage
	}
	return true, send(ctx, n.SharkfinBin, channel, text)
}
