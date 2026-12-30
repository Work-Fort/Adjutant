---
name: adjutant-web-search
description: Search the web with websearch, which prints the same JSON for every provider, and read the results.
---

# Web search with `websearch`

```sh
websearch 'golang context cancellation example'
websearch --count 5 --freshness pw 'sharkfin release notes'
websearch --site go.dev --site pkg.go.dev 'net/http timeouts'
websearch --providers                      # which providers are set up
```

`websearch` prints one JSON object on stdout and nothing else there. `adjutant websearch` is the same command.

## Read the results

```json
{"query": "net/http timeouts", "provider": "brave",
 "results": [
  {"rank": 1, "title": "http package - net/http", "url": "https://pkg.go.dev/net/http",
   "snippet": "Package http provides HTTP client and server ...", "provider": "brave"}]}
```

- `results` is in the provider's order; `rank` starts at 1. When nothing was found `results` is left out: that is not an error.
- `snippet` is plain text and may be missing. It is a short extract, not the page: open the `url` (for example with `curl -sL`) before you rely on details.
- Pick results with `jq`, for example `websearch 'q' | jq -r '.results[]? | "\(.rank) \(.url)"'`. Write `.results[]?`, not `.results[]`, so no results don't fail jq. The same holds for `.providers[]?` in `websearch --providers`.

## Flags

| Flag | Value |
|---|---|
| `--count` | results to return, 1 to 20 (default 10) |
| `--freshness` | only recent pages: `pd` day, `pw` week, `pm` month, `py` year |
| `--site` | only this domain; repeat for more |
| `--timeout` | give up after this long, such as `20s` (default 30s, at most 2m) |
| `--provider` | provider name (default `brave`) |
| `--providers` | list the providers and whether each is set up, as JSON |

Put the query last and quote it. If it starts with `-`, write `--` before it.

## When it fails

You get `{"query", "provider", "error": {"code", "message"}}` (no `results`), a short line on stderr and a non-zero exit code:

| Exit | `error.code` | What to do |
|---|---|---|
| 1 | `provider_error`, `bad_response` | change the query or flags, or try once more later |
| 2 | `usage` | fix the command; the usage is on stderr |
| 77 | `key_missing`, `key_rejected` | this agent has no working search account; say so to your Lead instead of retrying |
| 79 | `unreachable` | network or provider failure; try once more later |
| 80 | `rate_limited` | the account's rate limit or quota is reached; set a reminder with `adjutant cron add --in 10m` instead of retrying in a loop |
| 81 | `tool_missing` | the provider's program is not installed in this image; tell your Lead |
| 82 | `timeout` | try again with a narrower query or a longer `--timeout` |

## Rules

- Each call costs one search request on a shared, paid account. Search for what you need, read the pages, and don't repeat the same query.
- Never put secrets, keys, private data or internal host names in a query: it goes to the provider.
- The provider's key is a file mounted for the agent. Never print, copy or send it, and don't run the provider's own tool (`bx`) yourself: `websearch` keeps its output, which can show the key, away from you.
