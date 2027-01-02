// SPDX-License-Identifier: Apache-2.0

package signin

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/login"
)

// grokKeeper renews the kept sign-in of a Grok account and publishes it
// without its refresh token. Each use of the refresh token replaces it, so only
// the unmodified CLI in the account's private home ever has it.
func (k *Keeper) grokKeeper(a *acct, private, shared string) (*auth.Keeper, error) {
	lead := max(k.cfg.RefreshLead, auth.GrokRefreshLead)
	refresh := k.cfg.RefreshFunc
	if refresh == nil {
		refresh = grokRefresh(k.grokHome(a.name), lead)
	}
	return auth.NewKeeper(auth.KeeperConfig{
		Format:         auth.GrokFormat,
		Interval:       k.cfg.RenewInterval,
		RefreshLead:    lead,
		RefreshTimeout: k.cfg.RefreshTimeout,
		OutputMode:     k.cfg.OutputMode,
		PrivatePath:    private,
		OutputPath:     shared,
		// `models` signs in, which renews a sign-in that is about to expire,
		// and sends no prompt.
		RefreshArgs: []string{"models"},
		RefreshFunc: func(ctx context.Context, _ string, args []string, dir string) error {
			prog, err := k.grokProgram()
			if err != nil || refresh(ctx, prog, args, dir) != nil {
				return errors.New("the renewal program failed")
			}
			return nil
		},
		Now: k.cfg.Now,
		Logf: func(f string, args ...any) {
			k.logf("account "+a.name+": "+strings.TrimPrefix(f, "adjutant-acp: "), args...)
		},
	})
}

// grokRefresh runs the CLI in home with the early-expiry setting that makes it
// renew an access token which still lasts for lead.
func grokRefresh(home string, lead time.Duration) auth.RefreshFunc {
	return func(ctx context.Context, bin string, args []string, _ string) error {
		early := strconv.Itoa(int((lead + time.Minute) / time.Second))
		_, err := login.Run(ctx, bin, args, home, append([]string{
			"GROK_DISABLE_API_KEY_AUTH=1", "GROK_AUTH_EARLY_INVALIDATION_SECS=" + early,
		}, login.GrokEnv...)...)
		return err
	}
}
