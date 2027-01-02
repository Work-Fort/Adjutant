// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/signin"
)

const (
	// signInModelsCheck is how often the list of accounts is looked at.
	signInModelsCheck = 30 * time.Second
	// signInModelsRetry is the wait after a failed report of an account.
	signInModelsRetry = 5 * time.Minute
)

// runSignInKeeper is --auth-keeper with ADJUTANT_AUTH_KEEPER_SHARE_DIR: it
// serves the accounts that Hive lists for it, several at once, and starts the
// providers' own login programs for sign-ins that users ask for in the UI.
func runSignInKeeper(ctx context.Context, cfg config.Config) int {
	if cfg.HiveURL == "" {
		log.Printf("adjutant-acp: auth-keeper configuration error: HIVE_URL is required with ADJUTANT_AUTH_KEEPER_SHARE_DIR")
		return 1
	}
	api, err := hive.NewSignInClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS)
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper configuration error: %v", err)
		return 1
	}
	k, err := signin.New(signin.Config{
		API: api, ShareDir: cfg.AuthKeeperShareDir, StateDir: cfg.StateDir,
		ClaudeBin: cfg.ClaudeExplicit(), GrokBin: cfg.GrokExplicit(), ToolsDir: cfg.ToolsDir, ClaudeRefreshArgs: cfg.AuthKeeperClaudeArgs,
		RefreshLead: cfg.AuthKeeperRefreshLead, RefreshTimeout: cfg.AuthKeeperRefreshTimeout,
		OutputMode: cfg.AuthKeeperOutputMode, PollInterval: cfg.AuthKeeperPoll, RenewInterval: cfg.AuthKeeperInterval,
		Logf: log.Printf,
	})
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper configuration error: %v", err)
		return 1
	}
	log.Printf("adjutant-acp: starting sign-in keeper (share=%q, poll=%s, mode=%04o)", cfg.AuthKeeperShareDir, cfg.AuthKeeperPoll, cfg.AuthKeeperOutputMode)
	stopModels := startSignInModelReports(ctx, cfg, k)
	err = k.Run(ctx)
	stopModels()
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-acp: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-acp: auth-keeper shutting down")
	return 0
}

// startSignInModelReports reports the models of the listed claude-acp,
// github-copilot, grok-acp and agy-acp accounts: each one when it first appears, and
// then every modelsKeeperInterval. The Claude question needs no sign-in (see
// askConnectorModels), so it never touches an account's private home. A
// Copilot account is reported once its sign-in is on the share, and again
// right after each new sign-in (see askCopilotModels). So is a Grok account
// (see askGrokModels), also after each renewal. An Antigravity account
// is reported once the keeper keeps a sign-in of it, and again right after
// each new sign-in: `agy models` runs in the account's private home, under
// the account's lock (see signin.Keeper.AgyModels).
func startSignInModelReports(ctx context.Context, cfg config.Config, k *signin.Keeper) (stop func()) {
	r, err := newModelReporter(cfg)
	if err != nil || r.hive == nil {
		if err != nil {
			log.Printf("adjutant-acp: auth-keeper: model reports are off: %v", err)
		}
		return func() {}
	}
	r.keeper = true
	r.copilotToken = func(account string) string { return k.PublishedFiles(signin.KindCopilot)[account] }
	r.grokAuth = func(account string) string { return k.PublishedFiles(signin.KindGrok)[account] }
	r.agyModels = k.AgyModels
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		next := map[string]time.Time{}
		signedIn := map[string]time.Time{} // of each Copilot, Grok and Antigravity account reported for
		t := time.NewTicker(signInModelsCheck)
		defer t.Stop()
		for {
			now := time.Now()
			accounts := slices.Sorted(maps.Keys(k.Accounts(signin.KindClaude)))
			published := k.PublishedFiles(signin.KindCopilot)
			maps.Copy(published, k.PublishedFiles(signin.KindGrok))
			for a, file := range published {
				// Without a sign-in there is nothing to ask: the account is
				// left out until it is on the share.
				info, err := os.Stat(file)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				if t, ok := signedIn[a]; ok && !info.ModTime().Equal(t) {
					delete(next, a) // a new sign-in: report now
				}
				signedIn[a] = info.ModTime()
				accounts = append(accounts, a)
			}
			// An Antigravity account without a kept sign-in is left out:
			// `agy models` needs one.
			for a, saved := range k.KeptSignIns(signin.KindAntigravity) {
				if t, ok := signedIn[a]; ok && !saved.Equal(t) {
					delete(next, a) // a new sign-in: report now
				}
				signedIn[a] = saved
				accounts = append(accounts, a)
			}
			slices.Sort(accounts)
			for a := range signedIn {
				if !slices.Contains(accounts, a) {
					delete(signedIn, a)
				}
			}
			for a := range next {
				if !slices.Contains(accounts, a) {
					delete(next, a)
				}
			}
			var due []string
			for _, a := range accounts {
				if !now.Before(next[a]) {
					due = append(due, a)
				}
			}
			if len(due) > 0 {
				r.sizeCache = map[string]int{}
				for _, a := range due {
					rctx, c := context.WithTimeout(ctx, 60*time.Second)
					err := r.round(rctx, a, true, false, discard{})
					c()
					if err != nil {
						log.Printf("adjutant-acp: models: nothing sent for account %q: %v", a, err)
						next[a] = time.Now().Add(signInModelsRetry)
					} else {
						next[a] = time.Now().Add(modelsKeeperInterval)
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() { cancel(); wg.Wait() }
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
