// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/spawn"
)

// SendMessage posts text to channel via `sharkfin send` (text on stdin).
func SendMessage(ctx context.Context, sharkfinBin, channel, text string) error {
	if sharkfinBin == "" {
		sharkfinBin = "sharkfin"
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd, err := spawn.Runner(sendCtx, sharkfinBin, []string{"send", channel}, spawn.Options{})
	if err != nil {
		return fmt.Errorf("%s send %s: %w", sharkfinBin, channel, err)
	}
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s send %s: %w (%s)", sharkfinBin, channel, err, strings.TrimSpace(string(out)))
	}
	return nil
}
