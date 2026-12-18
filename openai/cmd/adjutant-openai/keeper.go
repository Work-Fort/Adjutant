// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/Work-Fort/Adjutant/openai/internal/auth"
	"github.com/Work-Fort/Adjutant/openai/internal/check"
	"github.com/Work-Fort/Adjutant/openai/internal/config"
	"github.com/Work-Fort/Adjutant/openai/internal/hive"
)

// runAuthKeeper runs the ChatGPT plan keeper until SIGTERM or SIGINT. It never
// watches Sharkfin, serves /livez or runs the agent loop.
func runAuthKeeper(settings config.KeeperSettings) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// The keeper needs Hive and the network settings, not a provider key.
	cfg, err := config.LoadUnresolvedFrom(check.Without(os.LookupEnv, keyVariables...))
	if err != nil {
		log.Printf("adjutant-openai: auth-keeper configuration error: %v", err)
		return 2
	}
	if cfg.HiveURL == "" {
		log.Printf("adjutant-openai: auth-keeper configuration error: HIVE_URL is required: the sign-in arrives through Hive")
		return 2
	}
	signIn, err := hive.NewSignInClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, settings.Account)
	if err != nil {
		log.Printf("adjutant-openai: auth-keeper configuration error: hive TLS: %v", err)
		return 2
	}
	transport, err := config.ProviderTransport(cfg.TLS)
	if err != nil {
		log.Printf("adjutant-openai: auth-keeper configuration error: TLS: %v", err)
		return 2
	}
	k, err := auth.NewKeeper(auth.KeeperConfig{
		Account:        settings.Account,
		OutputPath:     settings.OutputPath,
		StateDir:       settings.StateDir,
		Interval:       settings.Interval,
		RefreshLead:    settings.RefreshLead,
		RefreshTimeout: settings.RefreshTimeout,
		RequestTTL:     settings.RequestTTL,
		OutputMode:     settings.OutputMode,
		Hive:           signIn,
		HTTPClient:     &http.Client{Transport: transport, Timeout: settings.RefreshTimeout},
	})
	if err != nil {
		log.Printf("adjutant-openai: auth-keeper configuration error: %v", err)
		return 1
	}
	log.Printf("adjutant-openai: starting auth-keeper (account=%q, host_id=%s, interval=%s, refresh_lead=%s, mode=%04o, chatgpt_out=%q)",
		settings.Account, k.HostID(), settings.Interval, settings.RefreshLead, settings.OutputMode, settings.OutputPath)
	if err := k.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-openai: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-openai: auth-keeper shutting down")
	return 0
}
