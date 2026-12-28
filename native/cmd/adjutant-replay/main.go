// SPDX-License-Identifier: Apache-2.0

// Command adjutant-replay replays scripted long sessions (scenarios.json)
// against the native loop in three arms and writes results.jsonl, to measure
// whether agents follow the current Hive rules. It is a research harness: it
// never talks to Hive, Sharkfin, Flow or a shell, and every tool call is
// intercepted. Model requests go to an OpenAI-compatible endpoint. Before
// every provider attempt (retries, compaction and handoff included) the run
// reserves the attempt's worst case (prompt upper bound + output limit) against
// --max-total-tokens and counts it against --max-requests, and stops before
// sending when either would be exceeded. These caps bound token volume and
// request count only: they are not a guarantee about cost in money.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
	"github.com/Work-Fort/Adjutant/native/internal/replay"
)

// apiKeyEnv holds the endpoint key; keys never go on the command line.
const apiKeyEnv = "ADJUTANT_REPLAY_API_KEY"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, newClient, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-replay:", err)
		os.Exit(1)
	}
}

func newClient(baseURL, apiKey string) (loop.Completer, error) {
	return llm.NewClient(baseURL, apiKey, config.TLSConfig{})
}

type clientFactory func(baseURL, apiKey string) (loop.Completer, error)

func run(ctx context.Context, args []string, getenv func(string) string, mk clientFactory, stderr io.Writer) error {
	fs := flag.NewFlagSet("adjutant-replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	scenarios := fs.String("scenarios", "", "path of scenarios.json (required)")
	out := fs.String("out", "", "path of results.jsonl to write (required)")
	arms := fs.String("arms", "A,B,C", "comma-separated arms to run")
	maxTokens := fs.Int("max-total-tokens", 0, "hard ceiling on total tokens across the run (required, > 0)")
	maxRequests := fs.Int("max-requests", 0, "hard ceiling on model requests across the run (required, > 0)")
	maxOutputTokens := fs.Int("max-output-tokens", 2048, "output limit of every model request (required, > 0)")
	temperature := fs.Float64("temperature", 0, "sampling temperature, sent with every request")
	baseURL := fs.String("base-url", "", "OpenAI-compatible endpoint (key in "+apiKeyEnv+")")
	model := fs.String("model", "", "model name (required)")
	contextWindow := fs.Int("context-window", 128000, "context window of the model in tokens")
	maxTurns := fs.Int("max-turns", 20, "tool turns per burst")
	cacheRAMDisabled := fs.Bool("cache-ram-disabled", false, "record whether the server's RAM prompt cache is disabled (null in results when not given)")
	seedSupported := fs.Bool("seed-supported", false, "record that the endpoint honours a seed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case *scenarios == "" || *out == "":
		return errors.New("--scenarios and --out are required")
	case *maxTokens <= 0 || *maxRequests <= 0:
		return errors.New("--max-total-tokens and --max-requests must both be above 0")
	case *maxOutputTokens <= 0:
		return errors.New("--max-output-tokens must be above 0")
	case *model == "" || *baseURL == "":
		return errors.New("--model and --base-url are required")
	}
	var cacheRAM *bool
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "cache-ram-disabled" {
			cacheRAM = cacheRAMDisabled
		}
	})
	var armList []string
	for _, a := range strings.Split(*arms, ",") {
		a = strings.TrimSpace(a)
		if a != replay.ArmA && a != replay.ArmB && a != replay.ArmC {
			return fmt.Errorf("unknown arm %q", a)
		}
		armList = append(armList, a)
	}
	data, err := os.ReadFile(*scenarios)
	if err != nil {
		return err
	}
	f, err := replay.Parse(data)
	if err != nil {
		return err
	}
	client, err := mk(*baseURL, getenv(apiKeyEnv))
	if err != nil {
		return err
	}
	w, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer w.Close()
	enc := json.NewEncoder(w)
	opts := replay.Options{
		Model:     *model,
		Completer: client,
		Config: config.Config{
			Workspace:          os.TempDir(),
			ContextWindow:      *contextWindow,
			CompactThreshold:   0.9,
			CompactMaxBytes:    16384,
			MaxTurns:           *maxTurns,
			BashTimeout:        time.Minute,
			BashMaxOutputBytes: 32768,
			MaxOutputTokens:    *maxOutputTokens,
			Temperature:        temperature,
		},
		Arms:     armList,
		Limits:   replay.Limits{MaxTotalTokens: *maxTokens, MaxRequests: *maxRequests},
		Controls: replay.Controls{Temperature: *temperature, SeedSupported: *seedSupported, CacheRAMDisabled: cacheRAM},
	}
	runErr := replay.Run(ctx, f, opts, func(r replay.Result) error { return enc.Encode(r) })
	if closeErr := w.Close(); runErr == nil && closeErr != nil {
		runErr = closeErr
	}
	return runErr
}
