// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/catalog"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/network"
)

// runModels implements `adjutant-native models`: discover the models the
// resolved account offers and optionally push them to Hive's catalog.
func runModels(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("adjutant-native models", flag.ContinueOnError)
	push := fs.Bool("push", false, "Push discovered models to Hive PUT /v1/catalog/accounts/{account}/models (requires HIVE_URL)")
	account := fs.String("account", "", "Hive account name for --push (default: Hive profile account or ADJUTANT_ACCOUNT)")
	asJSON := fs.Bool("json", false, "Print models as a JSON array instead of one ID per line")
	max := fs.Int("max", catalog.DefaultMaxModels, fmt.Sprintf("Maximum models to keep (hard cap %d)", catalog.HardMaxModels))
	interval := fs.Duration("interval", 0, "Repeat discovery every interval until SIGTERM (0 = run once; minimum 1m)")
	timeout := fs.Duration("timeout", 60*time.Second, "Timeout for each discovery/push round")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		log.Printf("adjutant-native models: unexpected positional arguments: %v", fs.Args())
		return 2
	}
	if *interval != 0 && *interval < time.Minute {
		log.Printf("adjutant-native models: --interval must be 0 or at least 1m")
		return 2
	}
	if err := network.Setup(); err != nil {
		log.Printf("adjutant-native models: network settings: %v", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// A non-agent Hive identity (such as a catalog-push or admin identity used
	// with --account) has no /v1/agents/me*: use the env config instead.
	cfg, _, code := resolveConfigOpts(ctx, configExitCode, strings.TrimSpace(os.Getenv("FLOW_WORK_ITEM_ID")) != "", true)
	if code != 0 {
		return code
	}
	acct := *account
	if acct == "" {
		acct = cfg.Account
	}
	if *push {
		if cfg.HiveURL == "" {
			log.Printf("adjutant-native models: --push requires HIVE_URL")
			return 2
		}
		if acct == "" {
			log.Printf("adjutant-native models: --push requires --account (or a Hive profile account / ADJUTANT_ACCOUNT)")
			return 2
		}
	}

	for {
		roundCtx, cancel := context.WithTimeout(ctx, *timeout)
		err := modelsRound(roundCtx, cfg, acct, *push, *asJSON, *max, stdout)
		cancel()
		if err != nil {
			log.Printf("adjutant-native models: %v", err)
			if *interval == 0 {
				return 1
			}
		}
		if *interval == 0 {
			return 0
		}
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(*interval):
		}
	}
}

// discoverModelsFn is discoverModels; tests replace it (openai-chatgpt only
// talks to the official endpoint).
var discoverModelsFn = discoverModels // the bool: the list is whole

func modelsRound(ctx context.Context, cfg config.Config, account string, push, asJSON bool, max int, stdout io.Writer) error {
	models, whole, err := discoverModelsFn(ctx, cfg)
	if err != nil {
		return err
	}
	kept, dropped, cut := catalog.NormalizeCut(models, max)
	if dropped > 0 || cut > 0 {
		log.Printf("adjutant-native models: dropped %d invalid or duplicate and %d over-cap model(s)", dropped, cut)
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		if err := enc.Encode(kept); err != nil {
			return err
		}
	} else {
		for _, m := range kept {
			fmt.Fprintln(stdout, m.ID)
		}
	}
	if !push {
		return nil
	}
	complete := whole && cut == 0
	if !complete {
		log.Printf("adjutant-native models: the model list is not whole (cut off or more pages): pushing without complete")
	}
	if err := catalog.PushList(ctx, cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS, account, kept, complete); err != nil {
		return err
	}
	log.Printf("adjutant-native models: pushed %d model(s) for account %s (complete=%t)", len(kept), account, complete)
	return nil
}

func discoverModels(ctx context.Context, cfg config.Config) ([]catalog.Model, bool, error) {
	// A file-backed key (such as the ChatGPT keeper's hourly access token) is
	// read again every round, so --interval keeps working after it rotates.
	if cfg.OpenAIAPIKeyFile != "" {
		read := llm.ReadKeyFile
		if cfg.PlanUsage {
			read = llm.ReadPlanKeyFile
		}
		key, err := read(cfg.OpenAIAPIKeyFile)
		if err != nil {
			return nil, false, err
		}
		cfg.OpenAIAPIKey = key
	}
	if cfg.Harness == config.HarnessAnthropicLoop {
		c, err := anthropic.NewClient(anthropic.Options{
			BaseURL:    cfg.OpenAIBaseURL,
			APIKey:     cfg.OpenAIAPIKey,
			AuthScheme: cfg.AnthropicAuthScheme,
			TLS:        cfg.OpenAITLS,
			MaxRetries: cfg.LLMMaxRetries,
		})
		if err != nil {
			return nil, false, err
		}
		return catalog.ListAnthropicWhole(ctx, c.API())
	}
	transport, err := config.ProviderTransport(cfg.OpenAITLS)
	if err != nil {
		return nil, false, err
	}
	client := &http.Client{Transport: transport, Timeout: 60 * time.Second, CheckRedirect: sameOriginRedirect}
	models, whole, err := catalog.ListOpenAIWhole(ctx, client, cfg.OpenAIBaseURL, cfg.OpenAIAPIKey)
	if cfg.Provider == config.ProviderOpenAIChatGPT {
		// Provider openai-chatgpt refuses every default setting (temperature,
		// top_p, max_output_tokens, extra_body): pushing one would give Hive
		// a profile this runner refuses.
		for i := range models {
			models[i].DefaultSettings = nil
		}
	}
	return models, whole, err
}

// sameOriginRedirect follows a redirect only within the origin that the key
// was sent to.
func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 || req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return http.ErrUseLastResponse
	}
	return nil
}
