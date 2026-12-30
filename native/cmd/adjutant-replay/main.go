// SPDX-License-Identifier: Apache-2.0

// Command adjutant-replay replays scripted long sessions (scenarios.json)
// against the native loop in three arms (four with schema_version 2) and writes results.jsonl, to measure
// whether agents follow the current Hive rules. It is a research harness: it
// never talks to Hive, Sharkfin, Flow or a shell, and every tool call is
// intercepted. Model requests go to an OpenAI-compatible endpoint over Chat
// Completions (--harness openai-loop) or the Responses API (--harness
// responses-loop, with --plan-usage for a ChatGPT plan's access token). Before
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

// apiKeyEnv holds the endpoint key; keys never go on the command line. A key
// can come from a file instead (--key-file), never from both.
const apiKeyEnv = "ADJUTANT_REPLAY_API_KEY"

// clientSpec describes the inference client of a run.
type clientSpec struct {
	Harness string // config.HarnessOpenAILoop or config.HarnessResponsesLoop
	BaseURL string
	APIKey  string // from apiKeyEnv; "" when KeyFile is used
	KeyFile string // read again before every request
	// PlanUsage restricts Responses requests to what a ChatGPT plan accepts.
	PlanUsage   bool
	Temperature *float64 // nil = not sent
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, newClient, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "adjutant-replay:", err)
		os.Exit(1)
	}
}

// newClient builds the client of spec.Harness. The replay engine sets the
// temperature on every Chat Completions request itself; the Responses client
// sends ResponsesOptions.Temperature, which a ChatGPT plan refuses.
func newClient(spec clientSpec) (loop.Completer, error) {
	if spec.Harness == config.HarnessResponsesLoop {
		return llm.NewResponsesClient(llm.ResponsesOptions{
			BaseURL:     spec.BaseURL,
			APIKey:      spec.APIKey,
			KeyFile:     spec.KeyFile,
			Retry:       llm.DefaultRetryPolicy(),
			PlanUsage:   spec.PlanUsage,
			Temperature: spec.Temperature,
		})
	}
	c, err := llm.NewClient(spec.BaseURL, spec.APIKey, config.TLSConfig{})
	if err != nil {
		return nil, err
	}
	if spec.KeyFile != "" {
		c.SetKeyFile(spec.KeyFile)
	}
	return c, nil
}

type clientFactory func(clientSpec) (loop.Completer, error)

func run(ctx context.Context, args []string, getenv func(string) string, mk clientFactory, stderr io.Writer) error {
	fs := flag.NewFlagSet("adjutant-replay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	scenarios := fs.String("scenarios", "", "path of scenarios.json (required)")
	out := fs.String("out", "", "path of results.jsonl to write (required)")
	arms := fs.String("arms", "", "comma-separated arms to run (A, B, C, and D with schema_version 2); default each scenario's arm_order")
	diffSummary := fs.String("diff-summary", "", "path of a JSONL file to write the paired C-vs-D summary of what reached the model (one line per scenario run in both arms)")
	maxTokens := fs.Int("max-total-tokens", 0, "hard ceiling on total tokens across the run (required, > 0)")
	maxRequests := fs.Int("max-requests", 0, "hard ceiling on model requests across the run (required, > 0)")
	maxOutputTokens := fs.Int("max-output-tokens", 2048, "output limit of every model request (required, > 0)")
	temperature := fs.Float64("temperature", 0, "sampling temperature, sent with every request")
	baseURL := fs.String("base-url", "", "OpenAI-compatible endpoint (key in "+apiKeyEnv+" or --key-file); default "+config.OpenAIChatGPTBaseURL+" with --plan-usage")
	harness := fs.String("harness", config.HarnessOpenAILoop, "request API: "+config.HarnessOpenAILoop+" (Chat Completions) or "+config.HarnessResponsesLoop+" (Responses)")
	planUsage := fs.Bool("plan-usage", false, "use a ChatGPT plan's access token (openai-chatgpt); requires --harness "+config.HarnessResponsesLoop+" and --key-file")
	keyFile := fs.String("key-file", "", "file holding the endpoint key or access token, read before every request (instead of "+apiKeyEnv+")")
	model := fs.String("model", "", "model name (required)")
	contextWindow := fs.Int("context-window", 128000, "context window of the model in tokens")
	maxTurns := fs.Int("max-turns", 20, "tool turns per burst")
	cacheRAMDisabled := fs.Bool("cache-ram-disabled", false, "record whether the server's RAM prompt cache is disabled (null in results when not given)")
	seedSupported := fs.Bool("seed-supported", false, "record that the endpoint honours a seed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	apiKey := getenv(apiKeyEnv)
	if *planUsage && *baseURL == "" {
		*baseURL = config.OpenAIChatGPTBaseURL
	}
	switch {
	case *harness != config.HarnessOpenAILoop && *harness != config.HarnessResponsesLoop:
		return fmt.Errorf("--harness must be %s or %s, got %q", config.HarnessOpenAILoop, config.HarnessResponsesLoop, *harness)
	case *keyFile != "" && apiKey != "":
		return fmt.Errorf("--key-file and %s are mutually exclusive", apiKeyEnv)
	case *planUsage && *harness != config.HarnessResponsesLoop:
		return fmt.Errorf("--plan-usage requires --harness %s", config.HarnessResponsesLoop)
	case *planUsage && *keyFile == "":
		return errors.New("--plan-usage requires --key-file (the ChatGPT plan's access token file)")
	case *planUsage && set["temperature"]:
		return errors.New("--plan-usage cannot send --temperature: a ChatGPT plan refuses it")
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
	if set["cache-ram-disabled"] {
		cacheRAM = cacheRAMDisabled
	}
	data, err := os.ReadFile(*scenarios)
	if err != nil {
		return err
	}
	f, err := replay.Parse(data)
	if err != nil {
		return err
	}
	var armList []string
	if strings.TrimSpace(*arms) != "" {
		for _, a := range strings.Split(*arms, ",") {
			a = strings.TrimSpace(a)
			if !replay.ValidArm(f.SchemaVersion, a) {
				return fmt.Errorf("unknown arm %q for schema_version %d", a, f.SchemaVersion)
			}
			armList = append(armList, a)
		}
	}
	spec := clientSpec{Harness: *harness, BaseURL: *baseURL, APIKey: apiKey, KeyFile: *keyFile, PlanUsage: *planUsage}
	if !*planUsage {
		spec.Temperature = temperature
	}
	client, err := mk(spec)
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
			Temperature:        spec.Temperature,
			Harness:            *harness,
			PlanUsage:          *planUsage,
			OpenAIBaseURL:      *baseURL,
		},
		Arms:     armList,
		Limits:   replay.Limits{MaxTotalTokens: *maxTokens, MaxRequests: *maxRequests},
		Controls: replay.Controls{Temperature: spec.Temperature, SeedSupported: *seedSupported, CacheRAMDisabled: cacheRAM},
	}
	byArm := map[string]map[string]replay.Result{replay.ArmC: {}, replay.ArmD: {}}
	var order []string
	runErr := replay.Run(ctx, f, opts, func(r replay.Result) error {
		if m, ok := byArm[r.Arm]; ok {
			if _, seen := byArm[replay.ArmC][r.ScenarioID]; !seen {
				if _, seen := byArm[replay.ArmD][r.ScenarioID]; !seen {
					order = append(order, r.ScenarioID)
				}
			}
			m[r.ScenarioID] = r
		}
		return enc.Encode(r)
	})
	if closeErr := w.Close(); runErr == nil && closeErr != nil {
		runErr = closeErr
	}
	if *diffSummary != "" {
		if err := writeDiffSummary(*diffSummary, order, byArm); runErr == nil && err != nil {
			runErr = err
		}
	}
	return runErr
}

// writeDiffSummary writes one replay.InputDiff per scenario run in both arm C
// and arm D.
func writeDiffSummary(path string, order []string, byArm map[string]map[string]replay.Result) error {
	w, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for _, id := range order {
		c, okC := byArm[replay.ArmC][id]
		d, okD := byArm[replay.ArmD][id]
		if !okC || !okD {
			continue
		}
		if err := enc.Encode(replay.DiffInputs(c, d)); err != nil {
			w.Close()
			return err
		}
	}
	return w.Close()
}
