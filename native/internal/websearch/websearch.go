// SPDX-License-Identifier: Apache-2.0

// Package websearch is the standard web search tool for agents: `websearch`
// (or `adjutant websearch`). It prints one JSON result format whatever
// provider answers, so agents read every provider the same way.
//
// Providers are pluggable. Brave, through Brave's own `bx` CLI, is the first
// and the default. The provider's key is a file mounted read-only for the
// agent; it never comes from an environment variable or a flag, and it is
// never printed: provider errors are mapped to fixed messages, not passed on.
//
// The acp and native modules are separate, so each has its own copy.
package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Command is the subcommand of adjutant, and the name of the symlink, that
// RunCLI handles.
const Command = "websearch"

// Limits of the flags.
const (
	DefaultCount   = 10
	MaxCount       = 20
	DefaultTimeout = 30 * time.Second
	MaxTimeout     = 2 * time.Minute
	maxQueryBytes  = 400 // Brave rejects longer queries
)

const usage = `Usage: websearch [flags] [--] <query>

Searches the web and prints one JSON object on stdout, the same shape for
every provider:

  {"query": "...", "provider": "brave",
   "results": [{"rank": 1, "title": "...", "url": "https://...",
                "snippet": "...", "provider": "brave"}]}

On failure it prints {"query", "provider", "error": {"code", "message"}}
instead and exits non-zero. Messages never contain the provider's key.

Flags:
  --provider NAME   search provider (default brave); see --providers
  --providers       list the providers and whether each is set up, as JSON
  --count N         results to return, 1-20 (default 10)
  --freshness F     only recent pages: pd (day), pw (week), pm (month),
                    py (year)
  --site DOMAIN     only results from this domain; repeat for more
  --timeout D       give up after this long (default 30s, at most 2m)

Each search that reaches the provider also writes one usage line on stderr:
"websearch: usage provider=... tool=... tool_account_id=... scope=invocation
outcome=... results=N" (tool_account_id is the agent's Hive tool account,
"none" without Hive).

With Hive the key comes from the agent's Hive tool binding for the tool
(web-search.brave): the plain key in <auth share>/<ref>/api-key (default
/run/workfort-auth/<ref>/api-key), for example
$ADJUTANT_AUTH_SHARE_DIR/brave-search/api-key. Without a binding or that file
websearch exits 77 and sends nothing. Without Hive (single host) it reads bx's
older config.json: ~/.config/brave-search/config.json, else
/run/workfort-auth/brave-search/config.json.

Exit codes: 0 results (maybe none), 1 provider error, 2 usage error,
77 key missing or rejected, 79 provider unreachable, 80 rate limit or
quota reached, 81 provider tool missing, 82 timeout.

See also: adjutant skills show adjutant-web-search
`

// Exit codes, the same as `adjutant check` uses for the same causes.
const (
	ExitOK          = 0
	ExitFailed      = 1
	ExitUsage       = 2
	ExitKey         = 77
	ExitUnreachable = 79
	ExitLimit       = 80
	ExitToolMissing = 81
	ExitTimeout     = 82
)

// Error codes in the JSON output.
const (
	CodeUsage         = "usage"
	CodeNoKey         = "key_missing"
	CodeKeyRejected   = "key_rejected"
	CodeRateLimited   = "rate_limited"
	CodeUnreachable   = "unreachable"
	CodeTimeout       = "timeout"
	CodeToolMissing   = "tool_missing"
	CodeProviderError = "provider_error"
	CodeBadResponse   = "bad_response"
)

var exitFor = map[string]int{
	CodeUsage:         ExitUsage,
	CodeNoKey:         ExitKey,
	CodeKeyRejected:   ExitKey,
	CodeRateLimited:   ExitLimit,
	CodeUnreachable:   ExitUnreachable,
	CodeTimeout:       ExitTimeout,
	CodeToolMissing:   ExitToolMissing,
	CodeProviderError: ExitFailed,
	CodeBadResponse:   ExitFailed,
}

// Response is what websearch prints. Field names are those of the Proto JSON
// mapping, so the output stays the same when the generated Proto type
// (workfort.adjutant.v1 web search result) replaces this one.
type Response struct {
	Query    string   `json:"query"`
	Provider string   `json:"provider"`
	Results  []Result `json:"results"`
	Error    *Error   `json:"error,omitempty"`
}

// Result is one search result. Rank starts at 1, in the provider's order.
type Result struct {
	Rank     int32  `json:"rank"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Snippet  string `json:"snippet,omitempty"`
	Provider string `json:"provider"`
}

// Error is a failure, with one of the Code* values and a fixed message.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Query is what an agent asked for.
type Query struct {
	Text      string
	Count     int
	Freshness string
	Sites     []string
	Timeout   time.Duration
}

// Env is the outside world a provider sees; tests replace it.
type Env struct {
	Getenv   func(string) string
	LookPath func(string) (string, error)
	// Command builds the provider tool's command. Its stdin is empty.
	Command func(ctx context.Context, name string, args ...string) *exec.Cmd
}

// Provider is one search backend.
type Provider interface {
	Name() string
	// Ready returns nil when the provider is set up (key file and tool),
	// without searching.
	Ready(env Env) *Error
	// Search returns the results in rank order, at most q.Count.
	Search(ctx context.Context, env Env, q Query) ([]Result, *Error)
}

// Providers are all known providers; the first is the default.
var Providers = []Provider{brave{}}

func provider(name string) Provider {
	for _, p := range Providers {
		if p.Name() == name {
			return p
		}
	}
	return nil
}

// OSEnv is the real environment. command builds child processes: the
// runner's spawn.Tool, as every child of the runner binary starts there.
func OSEnv(command func(ctx context.Context, name string, args ...string) *exec.Cmd) Env {
	return Env{Getenv: os.Getenv, LookPath: exec.LookPath, Command: command}
}

type sites []string

func (s *sites) String() string     { return strings.Join(*s, ",") }
func (s *sites) Set(v string) error { *s = append(*s, v); return nil }

// RunCLI runs websearch with args (without the command name) and returns the
// exit code.
func RunCLI(args []string, env Env, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(Command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	providerName := fs.String("provider", Providers[0].Name(), "")
	list := fs.Bool("providers", false, "")
	count := fs.Int("count", DefaultCount, "")
	freshness := fs.String("freshness", "", "")
	timeout := fs.Duration("timeout", DefaultTimeout, "")
	var siteList sites
	fs.Var(&siteList, "site", "")

	q := Query{}
	fail := func(e *Error) int {
		writeJSON(stdout, Response{Query: q.Text, Provider: *providerName, Results: []Result{}, Error: e})
		fmt.Fprintf(stderr, "websearch: %s\n", e.Message)
		if e.Code == CodeUsage {
			fmt.Fprint(stderr, "\n"+usage)
		}
		return exitFor[e.Code]
	}
	usageErr := func(format string, a ...any) int {
		return fail(&Error{Code: CodeUsage, Message: fmt.Sprintf(format, a...)})
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return ExitOK
		}
		return usageErr("%v", err)
	}
	if len(args) == 1 && args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return ExitOK
	}
	p := provider(*providerName)
	if p == nil {
		return usageErr("unknown provider %q (see websearch --providers)", *providerName)
	}
	if *list {
		if fs.NArg() > 0 {
			return usageErr("--providers takes no query")
		}
		type status struct {
			Name    string `json:"name"`
			Default bool   `json:"default"`
			Ready   bool   `json:"ready"`
			Error   *Error `json:"error,omitempty"`
		}
		var out struct {
			Providers []status `json:"providers"`
		}
		for i, p := range Providers {
			e := p.Ready(env)
			out.Providers = append(out.Providers, status{Name: p.Name(), Default: i == 0, Ready: e == nil, Error: e})
		}
		writeJSON(stdout, out)
		return ExitOK
	}

	q = Query{Text: strings.TrimSpace(strings.Join(fs.Args(), " ")), Count: *count,
		Freshness: *freshness, Sites: siteList, Timeout: *timeout}
	switch {
	case q.Text == "":
		return usageErr("give a query")
	case len(q.Text) > maxQueryBytes:
		return usageErr("the query is longer than %d bytes", maxQueryBytes)
	case q.Count < 1 || q.Count > MaxCount:
		return usageErr("--count must be 1 to %d", MaxCount)
	case q.Freshness != "" && !slices.Contains([]string{"pd", "pw", "pm", "py"}, q.Freshness):
		return usageErr("--freshness must be pd, pw, pm or py")
	case q.Timeout <= 0 || q.Timeout > MaxTimeout:
		return usageErr("--timeout must be more than 0 and at most %s", MaxTimeout)
	}
	for _, s := range q.Sites {
		if s == "" || strings.ContainsAny(s, " /:\t") {
			return usageErr("--site takes a domain such as go.dev, not %q", s)
		}
	}

	if e := p.Ready(env); e != nil {
		return fail(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), q.Timeout)
	defer cancel()
	results, e := p.Search(ctx, env, q)
	if e == nil && ctx.Err() != nil {
		e = &Error{Code: CodeTimeout, Message: "no answer within " + q.Timeout.String()}
	}
	logUsage(stderr, p, env, results, e)
	if e != nil {
		return fail(e)
	}
	if results == nil {
		results = []Result{}
	}
	writeJSON(stdout, Response{Query: q.Text, Provider: p.Name(), Results: results})
	return ExitOK
}

// counted is a provider whose searches are counted on a Hive tool account.
type counted interface {
	// Tool is the Hive tool ID and the tool_account_id ("" = none).
	Tool(env Env) (tool, account string)
}

// logUsage writes the usage line of one search to stderr, for usage
// accounting (Allot keys tool usage on tool_account_id). It counts the
// invocation, not API requests, and holds no query, result or key.
func logUsage(stderr io.Writer, p Provider, env Env, results []Result, e *Error) {
	tool, account := "", ""
	if c, ok := p.(counted); ok {
		tool, account = c.Tool(env)
	}
	if tool == "" {
		tool = "none"
	}
	if account == "" {
		account = "none"
	}
	outcome := "ok"
	if e != nil {
		outcome = e.Code
	}
	fmt.Fprintf(stderr, "websearch: usage provider=%s tool=%s tool_account_id=%s scope=invocation outcome=%s results=%d\n",
		p.Name(), tool, account, outcome, len(results))
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// Dispatch runs websearch when args (os.Args) call it, as `websearch ...`
// through the symlink or as `adjutant websearch ...`. handled is false for
// any other command.
func Dispatch(args []string, command func(ctx context.Context, name string, args ...string) *exec.Cmd, stdout, stderr io.Writer) (code int, handled bool) {
	switch {
	case len(args) > 0 && filepath.Base(args[0]) == Command:
		return RunCLI(args[1:], OSEnv(command), stdout, stderr), true
	case len(args) > 1 && args[1] == Command:
		return RunCLI(args[2:], OSEnv(command), stdout, stderr), true
	}
	return 0, false
}
