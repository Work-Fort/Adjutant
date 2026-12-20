// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/signin"
)

const (
	// signInModelsCheck is how often the list of Claude accounts is looked at.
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
	api, err := signin.NewClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS)
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper configuration error: %v", err)
		return 1
	}
	claudeBin := cfg.ClaudeCodeExecutable
	if claudeBin == "" {
		claudeBin = "claude"
	}
	agyBin := ""
	if candidate := filepath.Join(cfg.ToolsDir, "bin", "agy"); fileExists(candidate) {
		agyBin = candidate
	}
	k, err := signin.New(signin.Config{
		API: api, ShareDir: cfg.AuthKeeperShareDir, StateDir: cfg.StateDir,
		ClaudeBin: claudeBin, AgyBin: agyBin, ClaudeRefreshArgs: cfg.AuthKeeperClaudeArgs,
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

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// startSignInModelReports reports the models of the listed claude-acp
// accounts: each one when it first appears, and then every
// modelsKeeperInterval. The question itself needs no sign-in (see
// askConnectorModels), so it never touches an account's private home.
func startSignInModelReports(ctx context.Context, cfg config.Config, k *signin.Keeper) (stop func()) {
	r, err := newModelReporter(cfg)
	if err != nil || r.hive == nil {
		if err != nil {
			log.Printf("adjutant-acp: auth-keeper: model reports are off: %v", err)
		}
		return func() {}
	}
	r.keeper = true
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		next := map[string]time.Time{}
		t := time.NewTicker(signInModelsCheck)
		defer t.Stop()
		for {
			now := time.Now()
			accounts := slices.Sorted(maps.Keys(k.Accounts(signin.KindClaude)))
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
