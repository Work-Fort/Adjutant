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
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Work-Fort/Adjutant/acp/internal/acpclient"
	"github.com/Work-Fort/Adjutant/acp/internal/auth"
	"github.com/Work-Fort/Adjutant/acp/internal/check"
	"github.com/Work-Fort/Adjutant/acp/internal/config"
	"github.com/Work-Fort/Adjutant/acp/internal/hive"
	"github.com/Work-Fort/Adjutant/acp/internal/login"
	"github.com/Work-Fort/Adjutant/acp/internal/network"
)

const (
	// modelsAccountKind is the kind of the Claude accounts.
	modelsAccountKind = "claude-acp"
	// modelsCopilotKind is the kind of the GitHub Copilot accounts. Their
	// models are those that the Copilot CLI offers in a session signed in
	// with the account's GitHub token.
	modelsCopilotKind = "github-copilot"
	// modelsGrokKind is the kind of the Grok accounts, asked like Copilot ones.
	modelsGrokKind = "grok-acp"
	// modelsAPIKind is the kind of the accounts whose models are also asked for.
	modelsAPIKind = "anthropic-api"
	// modelsKeeperInterval is the time between the rounds of --auth-keeper.
	modelsKeeperInterval = 6 * time.Hour
)

var errModelsUnknownMethod = errors.New("the connector does not know _providers/models")

// modelCatalog is what a round needs of Hive.
type modelCatalog interface {
	AccountModels(ctx context.Context, account string) (hive.AccountModels, error)
	Accounts(ctx context.Context) ([]hive.Account, error)
	Models(ctx context.Context, account string) ([]hive.CatalogModel, error)
	PutModels(ctx context.Context, account string, models []hive.PutModel, complete bool) error
}

// modelReporter reads the models that the installed connector knows and sends
// them to Hive as the whole list of an account.
type modelReporter struct {
	hive modelCatalog // nil without Hive
	// keeper is set for --auth-keeper: only the models of the account itself
	// are read from Hive, never those of other accounts.
	keeper bool
	// ask starts a new connector, asks it for its models and stops it.
	ask func(ctx context.Context, candidates []string) (acpclient.ProviderModels, error)
	// copilotToken returns the file with the GitHub token of a github-copilot
	// account ("" if unknown). Nil: no Copilot account is reported.
	copilotToken func(account string) string
	// askCopilot starts the Copilot CLI signed in with token, reads the
	// models of a new session and stops it.
	askCopilot func(ctx context.Context, token string) (acpclient.ProviderModels, error)
	// grokAuth returns the shared auth.json of a grok-acp account ("" if
	// unknown), and askGrok starts the Grok Build CLI signed in with it. Nil:
	// no Grok account is reported.
	grokAuth func(account string) string
	askGrok  func(ctx context.Context, signIn []byte) (acpclient.ProviderModels, error)
	// agyModels runs `agy models` for an Antigravity account in its private
	// home and returns the output. Nil: no Antigravity account is reported.
	agyModels func(ctx context.Context, account string) ([]byte, error)
	// sizes reads each model's real context size; nil reads none.
	sizes modelSizes
	// sizeCache keeps the sizes read in the current pass of modelRounds, so
	// that the accounts of a pass do not read a model twice. Nil: no sharing.
	sizeCache map[string]int
}

// round makes one report. It sends nothing, and says why in the error, unless
// every step worked. With push false it only prints the list.
func (r modelReporter) round(ctx context.Context, account string, push, asJSON bool, stdout io.Writer) error {
	var existing []hive.CatalogModel
	var candidates []string
	copilot, grok, agy := false, false, false
	if r.hive != nil && account != "" {
		got, err := r.hive.AccountModels(ctx, account)
		if err != nil {
			return fmt.Errorf("the models of account %s could not be read: %w%s", account, err, forbiddenHint(err))
		}
		kind := got.Kind
		if kind == "" {
			// Older Hive: the kind is only in the list of accounts.
			if kind, err = r.accountKind(ctx, account); err != nil {
				return err
			}
		}
		switch kind {
		case modelsAccountKind:
		case modelsCopilotKind:
			copilot = true
		case modelsGrokKind:
			grok = true
		case modelsAgyKind:
			agy = true
		default:
			return fmt.Errorf("account %s is of kind %q: only %s, %s, %s and %s accounts are reported", account, kind, modelsAccountKind, modelsCopilotKind, modelsGrokKind, modelsAgyKind)
		}
		existing = got.Models
		for _, m := range existing {
			candidates = append(candidates, m.ID)
		}
		if !r.keeper && !copilot && !grok && !agy {
			candidates = append(candidates, r.apiModels(ctx)...)
		}
	}
	candidates = slices.Compact(sortedStrings(candidates))

	var known acpclient.ProviderModels
	var err error
	if agy {
		if known, err = r.askAgy(ctx, account); err != nil {
			return err
		}
	} else if grok {
		if known, err = r.grokModels(ctx, account); err != nil {
			return err
		}
	} else if copilot {
		token, terr := r.copilotSignIn(account)
		if terr != nil {
			return terr
		}
		if known, err = r.askCopilot(ctx, token); err != nil {
			return fmt.Errorf("asking the Copilot CLI: %w", err)
		}
	} else if known, err = r.ask(ctx, candidates); err != nil {
		var call *acpclient.CallError
		if errors.As(err, &call) && call.Code == acpclient.MethodNotFound {
			return errModelsUnknownMethod
		}
		return fmt.Errorf("asking the connector: %w", err)
	}
	list := reportedModels(known, existing)
	if len(list) == 0 {
		return errors.New("the connector knows no model")
	}
	if r.sizes != nil && !copilot && !grok && !agy { // the sizes are those of Claude models
		withSizes(list, r.readSizes(ctx, modelIDs(list)))
	}
	if asJSON {
		if err := json.NewEncoder(stdout).Encode(list); err != nil {
			return err
		}
	} else {
		for _, m := range list {
			fmt.Fprintln(stdout, m.ID)
		}
	}
	if !push {
		return nil
	}
	if err := r.hive.PutModels(ctx, account, list, true); err != nil {
		return err
	}
	log.Printf("adjutant-acp: models: reported %d model(s) for account %s", len(list), account)
	return nil
}

// copilotSignIn reads the GitHub token of a github-copilot account. Without
// one, the account has no sign-in yet and nothing may be reported. The token
// never appears in an error.
func (r modelReporter) copilotSignIn(account string) (string, error) {
	if r.copilotToken == nil || r.askCopilot == nil {
		return "", fmt.Errorf("account %s is a %s account: its models are reported by the sign-in keeper", account, modelsCopilotKind)
	}
	path := r.copilotToken(account)
	if path == "" {
		return "", fmt.Errorf("account %s has no Copilot sign-in yet", account)
	}
	token, err := config.ReadSecretFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("account %s has no Copilot sign-in yet", account)
	}
	if err != nil {
		return "", fmt.Errorf("the Copilot sign-in of account %s could not be read: %w", account, err)
	}
	if !login.ValidGitHubToken(token) {
		return "", fmt.Errorf("the Copilot sign-in of account %s is not a GitHub token", account)
	}
	return token, nil
}

// grokModels lists the models of a grok-acp account with its shared sign-in,
// which has no refresh token. The sign-in never appears in an error.
func (r modelReporter) grokModels(ctx context.Context, account string) (acpclient.ProviderModels, error) {
	if r.grokAuth == nil || r.askGrok == nil {
		return acpclient.ProviderModels{}, fmt.Errorf("account %s is a %s account: its models are reported by the sign-in keeper", account, modelsGrokKind)
	}
	path := r.grokAuth(account)
	if path == "" {
		return acpclient.ProviderModels{}, fmt.Errorf("account %s has no Grok sign-in yet", account)
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return acpclient.ProviderModels{}, fmt.Errorf("account %s has no Grok sign-in yet", account)
	}
	if err != nil {
		return acpclient.ProviderModels{}, fmt.Errorf("the Grok sign-in of account %s could not be read: %w", account, err)
	}
	signIn, err := auth.StripGrokCredentials(raw)
	if err != nil {
		return acpclient.ProviderModels{}, fmt.Errorf("the Grok sign-in of account %s is not usable: %w", account, err)
	}
	known, err := r.askGrok(ctx, signIn)
	if err != nil {
		return acpclient.ProviderModels{}, fmt.Errorf("asking the Grok Build CLI: %w", err)
	}
	return known, nil
}

// askAgy lists the models of an Antigravity account with its own sign-in.
// Neither the output nor the sign-in appears in an error.
func (r modelReporter) askAgy(ctx context.Context, account string) (acpclient.ProviderModels, error) {
	if r.agyModels == nil {
		return acpclient.ProviderModels{}, fmt.Errorf("account %s is a %s account: its models are reported by the sign-in keeper", account, modelsAgyKind)
	}
	out, err := r.agyModels(ctx, account)
	if err != nil {
		return acpclient.ProviderModels{}, fmt.Errorf("asking agy: %w", err)
	}
	models, err := parseAgyModels(out)
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	return acpclient.ProviderModels{KnownModels: models}, nil
}

// readSizes reads the sizes that the pass has not read yet. All reads together
// get at most half of the round's remaining time, so that the report is still
// sent without the sizes that are missing.
func (r modelReporter) readSizes(ctx context.Context, ids []string) map[string]int {
	cache := r.sizeCache
	if cache == nil {
		cache = map[string]int{}
	}
	var todo []string
	for _, id := range ids {
		if _, ok := cache[id]; !ok {
			todo = append(todo, id)
		}
	}
	if len(todo) > 0 {
		sctx, cancel := ctx, context.CancelFunc(func() {})
		if dl, ok := ctx.Deadline(); ok {
			sctx, cancel = context.WithTimeout(ctx, time.Until(dl)/2)
		}
		for id, n := range r.sizes(sctx, todo) {
			if n > 0 {
				cache[id] = n
			}
		}
		cancel()
	}
	out := map[string]int{}
	for _, id := range ids {
		if n, ok := cache[id]; ok {
			out[id] = n
		}
	}
	return out
}

// forbiddenHint says what to do about a 403 of Hive.
func forbiddenHint(err error) string {
	var se *hive.StatusError
	if errors.As(err, &se) && se.Status == http.StatusForbidden {
		return " (forbidden: the identity needs agent:configure, or must be set as the keeper of this account in Hive)"
	}
	return ""
}

// accountKind reads the kind of account from the list of accounts. Without a
// kind there, nothing may be sent.
func (r modelReporter) accountKind(ctx context.Context, account string) (string, error) {
	accounts, err := r.hive.Accounts(ctx)
	if err != nil {
		return "", fmt.Errorf("the kind of account %s is not in its models and the accounts could not be read: %w", account, err)
	}
	for _, a := range accounts {
		if a.Name == account && a.Kind != "" {
			return a.Kind, nil
		}
	}
	return "", fmt.Errorf("the kind of account %s is not known", account)
}

// expected is a refusal that is normal for an identity without that access.
func expected(err error) bool {
	var se *hive.StatusError
	return errors.As(err, &se) && (se.Status == http.StatusForbidden || se.Status == http.StatusNotFound)
}

// apiModels returns the model IDs of the anthropic-api accounts, as far as
// they can be read. Candidates only widen the question: a failure is logged.
func (r modelReporter) apiModels(ctx context.Context) []string {
	accounts, err := r.hive.Accounts(ctx)
	if err != nil {
		if expected(err) {
			log.Printf("adjutant-acp: models: the %s accounts are not readable by this identity, asking without their models", modelsAPIKind)
		} else {
			log.Printf("adjutant-acp: models: the %s accounts could not be read, asking without their models: %v", modelsAPIKind, err)
		}
		return nil
	}
	var ids []string
	for _, a := range accounts {
		if a.Kind != modelsAPIKind {
			continue
		}
		models, err := r.hive.Models(ctx, a.Name)
		if err != nil {
			if !expected(err) {
				log.Printf("adjutant-acp: models: the models of account %s could not be read: %v", a.Name, err)
			}
			continue
		}
		for _, m := range models {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// reportedModels is what the connector knows, plus each model already listed
// for the account that it knows only as another name of a known model: such a
// model still works, so it must not be retired.
func reportedModels(known acpclient.ProviderModels, existing []hive.CatalogModel) []hive.PutModel {
	var out []hive.PutModel
	seen := map[string]bool{}
	names := map[string]string{}
	for _, m := range known.KnownModels {
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		names[id] = strings.TrimSpace(m.Name)
		out = append(out, hive.PutModel{ID: id, DisplayName: names[id]})
	}
	listed := map[string]hive.CatalogModel{}
	for _, m := range existing {
		listed[m.ID] = m
	}
	for _, c := range known.KnownCandidates {
		have, ok := listed[c.ID]
		if !ok || seen[c.ID] || c.KnownID == "" {
			continue
		}
		seen[c.ID] = true
		name := have.DisplayName
		if name == "" {
			name = names[c.KnownID]
		}
		out = append(out, hive.PutModel{ID: c.ID, DisplayName: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func sortedStrings(in []string) []string {
	out := slices.DeleteFunc(slices.Clone(in), func(s string) bool { return strings.TrimSpace(s) == "" })
	sort.Strings(out)
	return out
}

// newModelReporter is the reporter of cfg. Tests replace it.
var newModelReporter = func(cfg config.Config) (modelReporter, error) {
	r := modelReporter{ask: func(ctx context.Context, candidates []string) (acpclient.ProviderModels, error) {
		return askConnectorModels(ctx, cfg, candidates)
	}, askCopilot: func(ctx context.Context, token string) (acpclient.ProviderModels, error) {
		return askCopilotModels(ctx, cfg, token)
	}, askGrok: func(ctx context.Context, signIn []byte) (acpclient.ProviderModels, error) {
		return askGrokModels(ctx, cfg, signIn)
	}, sizes: claudeModelSizes(cfg)}
	if cfg.HiveURL != "" {
		c, err := hive.NewCatalogClient(cfg.HiveURL, cfg.HiveToken, cfg.HiveTLS)
		if err != nil {
			return r, err
		}
		r.hive = c
	}
	return r, nil
}

// askConnectorModels starts a new connector, so that it does not answer from
// its cache, and stops it again, also after an error or a timeout.
func askConnectorModels(ctx context.Context, cfg config.Config, candidates []string) (acpclient.ProviderModels, error) {
	dir, err := os.MkdirTemp("", "adjutant-models-*")
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer os.RemoveAll(dir)
	// The question needs no sign-in: Claude Code starts in a new empty config
	// folder, never in the real one (in keeper mode it holds the only refresh
	// token), and gets no Claude credentials.
	cfgDir := filepath.Join(dir, "claude-config")
	if err := os.Mkdir(cfgDir, 0o700); err != nil {
		return acpclient.ProviderModels{}, err
	}
	env := []string{"CLAUDE_CONFIG_DIR=" + cfgDir}
	if bin := claudeExecutable(cfg); bin != "" {
		env = append(env, "CLAUDE_CODE_EXECUTABLE="+bin)
	}
	// Always claude-agent-acp, whatever ADJUTANT_ACP_MODE says.
	bin, args := cfg.ClaudeConnector()
	c, err := acpclient.StartForCheck(bin, args, dir, env,
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN")
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer c.CloseGroup(checkMaxCloseTime)
	if err := c.Initialize(ctx, clientCapabilities(cfg)); err != nil {
		return acpclient.ProviderModels{}, err
	}
	return c.ProviderModels(ctx, candidates)
}

// copilotModelEnv are the inherited variables that could sign the Copilot CLI
// in with another account, or point it at another home.
var copilotModelEnv = []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "COPILOT_HOME"}

// askCopilotModels starts the Copilot CLI's ACP server, signed in with token
// and in a new empty home, opens a session and returns the models that the
// session offers. It stops the CLI again, also after an error or a timeout.
func askCopilotModels(ctx context.Context, cfg config.Config, token string) (acpclient.ProviderModels, error) {
	dir, err := os.MkdirTemp("", "adjutant-copilot-models-*")
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer os.RemoveAll(dir)
	home := filepath.Join(dir, "copilot-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		return acpclient.ProviderModels{}, err
	}
	if err := os.WriteFile(filepath.Join(home, "settings.json"), []byte(`{"autoUpdate":false}`+"\n"), 0o600); err != nil {
		return acpclient.ProviderModels{}, err
	}
	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return acpclient.ProviderModels{}, err
	}
	bin, args := cfg.CopilotConnector()
	// The token goes only into the CLI's environment, never into a log.
	c, err := acpclient.StartForCheck(bin, args, work, []string{"COPILOT_HOME=" + home, "COPILOT_GITHUB_TOKEN=" + token}, copilotModelEnv...)
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer c.CloseGroup(checkMaxCloseTime)
	if err := c.Initialize(ctx, nil); err != nil {
		return acpclient.ProviderModels{}, err
	}
	if _, err := c.NewSession(ctx, work); err != nil {
		return acpclient.ProviderModels{}, err
	}
	return acpclient.ProviderModels{KnownModels: c.SessionModels()}, nil
}

// askGrokModels starts the Grok Build CLI's ACP server in a new home that only
// has signIn, opens a session and returns the models that the session offers.
// It stops the CLI again, also after an error or a timeout.
func askGrokModels(ctx context.Context, cfg config.Config, signIn []byte) (acpclient.ProviderModels, error) {
	dir, err := os.MkdirTemp("", "adjutant-grok-models-*")
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer os.RemoveAll(dir)
	home, work := filepath.Join(dir, "grok-home"), filepath.Join(dir, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return acpclient.ProviderModels{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(home, config.GrokAuthName), signIn, 0o600); err != nil {
		return acpclient.ProviderModels{}, err
	}
	bin, args := cfg.GrokConnector()
	c, err := acpclient.StartForCheck(bin, args, work, append(grokBaseEnv(home), grokNoAPIKey), config.GrokAccountEnv()...)
	if err != nil {
		return acpclient.ProviderModels{}, err
	}
	defer c.CloseGroup(checkMaxCloseTime)
	if err := c.Initialize(ctx, nil); err != nil {
		return acpclient.ProviderModels{}, err
	}
	if _, err := c.NewSession(ctx, work); err != nil {
		return acpclient.ProviderModels{}, err
	}
	return acpclient.ProviderModels{KnownModels: c.SessionModels()}, nil
}

// modelRounds makes rounds for accounts, once or every interval, until ctx
// ends. A failed round is logged and, with an interval, followed by the next.
// It returns the number of failed rounds of the last pass.
func modelRounds(ctx context.Context, r modelReporter, accounts []string, push, asJSON bool, interval, timeout time.Duration, stdout io.Writer) int {
	for {
		failed := 0
		r.sizeCache = map[string]int{} // sizes are read once per pass
		for _, account := range accounts {
			roundCtx, cancel := context.WithTimeout(ctx, timeout)
			err := r.round(roundCtx, account, push, asJSON, stdout)
			cancel()
			if err != nil {
				failed++
				log.Printf("adjutant-acp: models: nothing sent for account %q: %v", account, err)
			}
		}
		if interval == 0 {
			return failed
		}
		select {
		case <-ctx.Done():
			return failed
		case <-time.After(interval):
		}
	}
}

type accountFlags []string

func (a *accountFlags) String() string     { return strings.Join(*a, ",") }
func (a *accountFlags) Set(v string) error { *a = append(*a, strings.TrimSpace(v)); return nil }

// runModels implements `adjutant-acp models`: ask the installed connector for
// its models and optionally report them to Hive as the whole list of each
// account. Run one reporter for each account: its answer depends on the
// version of the connector.
func runModels(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("adjutant-acp models", flag.ContinueOnError)
	push := fs.Bool("push", false, "Report the models to Hive (PUT /v1/catalog/accounts/{account}/models with complete: true; requires HIVE_URL)")
	var accounts accountFlags
	fs.Var(&accounts, "account", "Hive account (kind claude-acp) to read and report (repeatable); github-copilot, grok-acp and agy-acp accounts are reported by the sign-in keeper")
	asJSON := fs.Bool("json", false, "Print models as JSON instead of one ID per line")
	interval := fs.Duration("interval", 0, "Repeat every interval until SIGTERM (0 = run once; minimum 1m)")
	timeout := fs.Duration("timeout", 60*time.Second, "Timeout for each round")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		log.Printf("adjutant-acp models: unexpected positional arguments: %v", fs.Args())
		return 2
	}
	if *interval != 0 && *interval < time.Minute {
		log.Printf("adjutant-acp models: --interval must be 0 or at least 1m")
		return 2
	}
	if *timeout <= 0 {
		log.Printf("adjutant-acp models: --timeout must be positive")
		return 2
	}
	for _, a := range accounts {
		if a == "" {
			log.Printf("adjutant-acp models: --account must not be empty")
			return 2
		}
	}
	if err := network.Setup(); err != nil {
		log.Printf("adjutant-acp models: network settings: %v", err)
		return 2
	}

	// No Hive profile and no sign-in are needed, so a Hive identity that is
	// not an agent works: only the environment is read.
	lookup := check.Lookup(os.LookupEnv)
	cfg, err := config.LoadFromLookup(lookup)
	if errors.Is(err, config.ErrNoKey) {
		cfg, err = config.LoadFromLookup(check.Without(lookup, "ANTHROPIC_API_KEY_FILE", "ANTHROPIC_API_KEY"))
	}
	if err != nil {
		log.Printf("adjutant-acp models: config error: %v", err)
		return 1
	}
	if *push {
		if cfg.HiveURL == "" {
			log.Printf("adjutant-acp models: --push requires HIVE_URL")
			return 2
		}
		if len(accounts) == 0 {
			log.Printf("adjutant-acp models: --push requires --account")
			return 2
		}
	}
	if len(accounts) == 0 {
		accounts = accountFlags{""} // only prints what the connector knows
	}
	r, err := newModelReporter(cfg)
	if err != nil {
		log.Printf("adjutant-acp models: %v", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if modelRounds(ctx, r, accounts, *push, *asJSON, *interval, *timeout, stdout) > 0 {
		return 1
	}
	return 0
}

// startKeeperModelReports runs the rounds of `models --push` in the
// background for --auth-keeper, if Hive and an account are configured: at
// start, then every modelsKeeperInterval. A failure only gets logged. The
// returned function stops them and waits.
func startKeeperModelReports(ctx context.Context, cfg config.Config) (stop func()) {
	if cfg.HiveURL == "" || len(cfg.ModelAccounts) == 0 {
		return func() {}
	}
	r, err := newModelReporter(cfg)
	if err != nil {
		log.Printf("adjutant-acp: auth-keeper: model reports are off: %v", err)
		return func() {}
	}
	r.keeper = true
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		modelRounds(ctx, r, cfg.ModelAccounts, true, false, modelsKeeperInterval, 60*time.Second, io.Discard)
	}()
	log.Printf("adjutant-acp: auth-keeper: reporting the models of %s to Hive every %s", strings.Join(cfg.ModelAccounts, ", "), modelsKeeperInterval)
	return func() { cancel(); wg.Wait() }
}

func modelIDs(list []hive.PutModel) []string {
	ids := make([]string, len(list))
	for i, m := range list {
		ids[i] = m.ID
	}
	return ids
}

// claudeExecutable looks the Claude program up now (explicit path, tools
// folder, PATH), so a program added after the start is found. If it is not
// found, the configured value is kept.
func claudeExecutable(cfg config.Config) string {
	explicit := cfg.ClaudeExplicit()
	if explicit == "" && strings.Contains(cfg.ClaudeCodeExecutable, "/") {
		explicit = cfg.ClaudeCodeExecutable // resolved at the start: kept
	}
	if p, err := login.Find(explicit, cfg.ToolsDir, "claude"); err == nil {
		return p
	}
	return cfg.ClaudeCodeExecutable
}
