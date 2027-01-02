// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Work-Fort/Adjutant/native/internal/auth"
	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/check"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/hive"
)

// runAuthKeeper runs the ChatGPT plan keeper, for all accounts that Hive assigns
// to it or for a single one, until SIGTERM or SIGINT. It never watches Sharkfin,
// serves /livez or runs the agent loop.
func runAuthKeeper(settings config.KeeperSettings) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	if err := settings.CheckMode(); err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: %v", err)
		return 2
	}
	// The keeper needs Hive and the network settings, not a provider key.
	cfg, err := config.LoadUnresolvedFrom(check.Without(os.LookupEnv, keyVariables...))
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: %v", err)
		return 2
	}
	if cfg.HiveURL == "" {
		log.Printf("adjutant-native: auth-keeper configuration error: HIVE_URL is required: the sign-in arrives through Hive")
		return 2
	}
	transport, err := config.ProviderTransport(cfg.TLS)
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: TLS: %v", err)
		return 2
	}
	httpClient := &http.Client{Transport: transport, Timeout: settings.RefreshTimeout}
	if settings.ShareDir != "" {
		return runMultiKeeper(ctx, settings, cfg, httpClient)
	}
	signIn, err := hive.NewSignInClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, settings.Account)
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: hive TLS: %v", err)
		return 2
	}
	k, err := auth.NewKeeper(auth.KeeperConfig{
		Account:        settings.Account,
		OutputPath:     settings.OutputPath,
		StateDir:       settings.StateDir,
		Interval:       settings.Interval,
		ProbeInterval:  settings.ProbeInterval,
		RefreshLead:    settings.RefreshLead,
		RefreshTimeout: settings.RefreshTimeout,
		RequestTTL:     settings.RequestTTL,
		OutputMode:     settings.OutputMode,
		Hive:           signIn,
		HTTPClient:     httpClient,
	})
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: %v", err)
		return 1
	}
	log.Printf("adjutant-native: starting auth-keeper (account=%q, host_id=%s, interval=%s, refresh_lead=%s, mode=%04o, chatgpt_out=%q)",
		settings.Account, k.HostID(), settings.Interval, settings.RefreshLead, settings.OutputMode, settings.OutputPath)
	if err := k.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-native: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-native: auth-keeper shutting down")
	return 0
}

// runMultiKeeper serves every ChatGPT and API key account whose keeper is this
// identity.
func runMultiKeeper(ctx context.Context, settings config.KeeperSettings, cfg config.Config, httpClient *http.Client) int {
	lister, err := hive.NewSignInLister(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS)
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: hive TLS: %v", err)
		return 2
	}
	m, err := auth.NewMulti(auth.MultiConfig{
		ShareDir:       settings.ShareDir,
		StateDir:       settings.StateDir,
		Interval:       settings.Interval,
		ProbeInterval:  settings.ProbeInterval,
		RefreshLead:    settings.RefreshLead,
		RefreshTimeout: settings.RefreshTimeout,
		RequestTTL:     settings.RequestTTL,
		OutputMode:     settings.OutputMode,
		HTTPClient:     httpClient,
		Accounts:       lister,
		SignIn: func(account string) (auth.SignInAPI, error) {
			return hive.NewSignInClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, account)
		},
		PushModels: func(ctx context.Context, account, accessToken string) (int, error) {
			return pushPlanModels(ctx, cfg, account, accessToken)
		},
		PushAPIModels: func(ctx context.Context, account, kind, baseURL, apiKey string) (int, error) {
			return pushAPIKeyModels(ctx, cfg, account, kind, baseURL, apiKey)
		},
	})
	if err != nil {
		log.Printf("adjutant-native: auth-keeper configuration error: %v", err)
		return 1
	}
	log.Printf("adjutant-native: starting auth-keeper for all assigned accounts (host_id=%s, interval=%s, refresh_lead=%s, mode=%04o, share_dir=%q)",
		m.HostID(), settings.Interval, settings.RefreshLead, settings.OutputMode, settings.ShareDir)
	if err := m.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("adjutant-native: auth-keeper stopped with error: %v", err)
		return 1
	}
	log.Printf("adjutant-native: auth-keeper shutting down")
	return 0
}

// pushPlanModels reads the models of a ChatGPT plan with its access token and
// pushes them to Hive, as `adjutant-native models --push` does.
func pushPlanModels(ctx context.Context, cfg config.Config, account, accessToken string) (int, error) {
	if err := config.CheckPlanCredential(accessToken); err != nil {
		return 0, err
	}
	cfg.Provider = config.ProviderOpenAIChatGPT
	cfg.Harness = config.HarnessResponsesLoop
	cfg.PlanUsage = true
	cfg.OpenAIBaseURL = config.OpenAIChatGPTBaseURL
	cfg.OpenAIAPIKey, cfg.OpenAIAPIKeyFile = accessToken, ""
	cfg.OpenAITLS = cfg.TLS
	models, whole, err := discoverModelsFn(ctx, cfg)
	if err != nil {
		return 0, err
	}
	kept, _, cut := catalog.NormalizeCut(models, catalog.DefaultMaxModels)
	complete := whole && cut == 0
	if !complete {
		log.Printf("adjutant-native: auth-keeper: the model list of %s is not whole: pushing without complete", account)
	}
	return len(kept), hive.PushModels(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, account, kept, complete)
}

// pushAPIKeyModels reads the models of an API key account with its key and
// pushes them to Hive. baseURL "" is the provider's default address.
func pushAPIKeyModels(ctx context.Context, cfg config.Config, account, kind, baseURL, apiKey string) (int, error) {
	switch kind {
	case auth.KindAnthropicAPI:
		cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL = config.ProviderAnthropic, config.HarnessAnthropicLoop, config.AnthropicBaseURL
	case auth.KindGoogleAPI:
		cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL = config.ProviderGoogle, config.HarnessOpenAILoop, config.GoogleOpenAIBaseURL
	case auth.KindOpenAICompat:
		cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL = config.ProviderOpenAICompatible, config.HarnessOpenAILoop, ""
	case auth.KindXAIAPI:
		// As in the runner, the key never goes to another host.
		if baseURL != "" && strings.TrimRight(baseURL, "/") != config.XAIBaseURL {
			return 0, fmt.Errorf("accounts of kind %s only use %s", kind, config.XAIBaseURL)
		}
		cfg.Provider, cfg.Harness, cfg.OpenAIBaseURL = config.ProviderXAI, config.HarnessResponsesLoop, config.XAIBaseURL
	default:
		return 0, fmt.Errorf("account kind %q has no model list", kind)
	}
	if baseURL != "" {
		if err := config.ValidateBaseURL(baseURL); err != nil {
			return 0, err
		}
		cfg.OpenAIBaseURL = baseURL
	}
	if cfg.OpenAIBaseURL == "" {
		return 0, errors.New("the account has no base_url")
	}
	cfg.PlanUsage = false
	cfg.OpenAIAPIKey, cfg.OpenAIAPIKeyFile = apiKey, ""
	cfg.OpenAITLS = cfg.TLS
	models, whole, err := discoverModelsFn(ctx, cfg)
	if err != nil {
		return 0, err
	}
	kept, _, cut := catalog.NormalizeCut(models, catalog.DefaultMaxModels)
	complete := whole && cut == 0
	if !complete {
		log.Printf("adjutant-native: auth-keeper: the model list of %s is not whole: pushing without complete", account)
	}
	return len(kept), hive.PushModels(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, account, kept, complete)
}
