// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// SendMessage posts text to channel via `sharkfin send` (text on stdin).
func SendMessage(ctx context.Context, sharkfinBin, channel, text string) error {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(sendCtx, sharkfinBin, "send", channel)
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s send %s: %w (%s)", sharkfinBin, channel, err, strings.TrimSpace(string(out)))
	}
	return nil
}
