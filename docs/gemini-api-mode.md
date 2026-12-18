# Gemini API Mode (`adjutant-native` + `ADJUTANT_PROVIDER=google`)

Use this mode to run an Adjutant agent (typically a Team Lead) on the **Gemini API with a paid Google AI Studio key**
instead of `adjutant-acp` + `agy` (Antigravity). This is the fallback for when Antigravity Gemini quota runs out
before it resets. It needs no new runtime. `adjutant-native` talks to Gemini's OpenAI-compatible endpoint:

```
https://generativelanguage.googleapis.com/v1beta/openai
```

It authenticates with a bearer API key that is read from a file.

## What `ADJUTANT_PROVIDER=google` changes

| Area | Behaviour |
|---|---|
| Base URL | Defaults to the endpoint above when `ADJUTANT_OPENAI_BASE_URL` is unset. Set it explicitly to go through a proxy. |
| API key | **File only.** Set `ADJUTANT_OPENAI_API_KEY_FILE`, or its alias `ADJUTANT_GOOGLE_API_KEY_FILE`. A key passed in `ADJUTANT_OPENAI_API_KEY` is refused. A missing or empty file is a config error. |
| Thought signatures | `extra_content.google.thought_signature` on tool calls and assistant messages is kept byte-for-byte in history, including the compaction request, and sent back on later turns. Without it, Gemini rejects multi-turn function calling with HTTP 400. |
| Reasoning | The non-standard `reasoning_budget_tokens` is never sent. `ADJUTANT_REASONING_BUDGET_TOKENS` and `ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS` map to `reasoning_effort`: `0` omits it (model default), `≤1024` gives `low`, `≤8192` gives `medium`, and anything higher gives `high`. With the defaults, normal turns run at `medium` and compaction at `low`. `ADJUTANT_REASONING_EFFORT` and `ADJUTANT_COMPACT_REASONING_EFFORT`, if set, are sent instead of the mapped value. |
| Tool calls | Missing tool-call IDs are synthesized (`call_adj_<random hex>`, unique across restarts) and reused for the matching tool result. Tool calls that arrive whole, with a missing or shared stream `index` (also across chunks when ids are empty), are kept as separate calls. `content: null` is accepted. |
| Tool schemas | A google-only sanitizer removes keywords Gemini rejects (`$schema`, `$defs`/`$ref`, `additionalProperties`, `default`, `examples`, `exclusiveMinimum`, …) and unsupported string `format`s. It also rewrites `const` as a one-value `enum`, folds `oneOf` into `anyOf` (combined with an existing `anyOf`), merges `allOf` members into the parent schema (properties merged with the parent winning, `required` unioned; Gemini has no `allOf`), and `["T","null"]` as `type: T, nullable: true`. |
| Errors | Parses both `{"error":{…}}` and Gemini's list-wrapped `[{"error":{…}}]`. "Input token count exceeds the maximum" maps to context overflow, which triggers the usual compaction and retry. |
| Usage | `stream_options.include_usage` is sent, and per-turn token totals reach the `prompt_done` hook (`ADJUTANT_TURN_*_TOKENS`). |
| Metadata | `ADJUTANT_PROVIDER=google` is exported to the bash tool and the `prompt_done` hook. This is the `provider` value for Sharkfin agent metadata. |

### Quota, rate limits and overload

A response of HTTP `429` or `503`, or one with status `RESOURCE_EXHAUSTED` or `UNAVAILABLE` (including an SSE error
chunk), is retried with exponential backoff and jitter:

- The default is **4 retries**, waiting about 2s, then 4s, 8s and 16s.
- A server `Retry-After` header, or Gemini's `google.rpc.RetryInfo.retryDelay`, is honoured.
- If the server asks for a wait longer than `ADJUTANT_LLM_RETRY_MAX_DELAY` (default `60s`), for example once a daily
  quota is used up, the runner stops retrying straight away.

Once retries are exhausted, the turn fails with a quota error. The runner then posts one notice to the channel the
message came from, once per outage and at most once per channel every 15 minutes, and **keeps running**. It does not
crash-loop. It keeps the messages and tries again by itself, after waits of 30 seconds up to 5 minutes. Tune the retries with `ADJUTANT_LLM_MAX_RETRIES` (`0` disables them) and
`ADJUTANT_LLM_RETRY_MAX_DELAY`. The same retry policy applies to every provider.

## Models

Set `ADJUTANT_OPENAI_MODEL` explicitly. It takes precedence over the model configured in Hive, which for an `agy`
agent is an Antigravity model name.

| Model ID | Use |
|---|---|
| `gemini-4-neon` | Recommended default for Leads |
| `gemini-3.1-pro-preview` | Lead fallback if `gemini-4-neon` is unavailable to your key; thought signatures are mandatory here, and they are handled |
| `gemini-3.8-flash` | Cheaper or faster; fine for workers |
| `gemini-3.5-flash-lite` | Cheapest; default for `mise run native:smoke-gemini` |

Google retires older models for new API keys: as of 2026-12-14, `gemini-2.5-*` and `gemini-4-argon` return
`404 ... no longer available to new users` on a freshly issued key, even though older keys may still reach them.
Do not assume a model in this table (or in a running deployment) is still served to your key.

Model availability changes, so check what your key can use:

Keep the key off curl's argv (`$(cat key)` as an argument puts it in the process list). Write the header to a private
temp file with the shell's `printf` builtin (builtins are not exec'd, so nothing shows in `ps`) and pass it with
`-H @file`:

```sh
hdr=$(mktemp) && trap 'rm -f "$hdr"' EXIT   # mktemp creates the file with mode 0600
printf 'Authorization: Bearer %s\n' "$(tr -d '[:space:]' </run/secrets/gemini-api-key)" >"$hdr"
curl -s -H @"$hdr" https://generativelanguage.googleapis.com/v1beta/openai/models | jq -r '.data[].id'
```

Gemini models have a context window of about 1M tokens, but cost grows with prompt size. Keep
`ADJUTANT_CONTEXT_WINDOW` modest (for example `200000`) so that compaction keeps per-turn input bounded.

## Secret contract

- Use **one file that contains only the API key**. Surrounding whitespace and a trailing newline are trimmed. Use mode
  `0600`, owned by the container user, and mount it read-only.
- Never pass the key in `argv`, in an env value, in a URL, or in a Flow template. Never commit it.
- The `prompt_done` hook environment never receives the key, because the runner reads it from the file.

```sh
install -m 0600 /dev/stdin /srv/secrets/gemini-api-key <<<"$KEY_FROM_YOUR_SECRET_STORE"
```

## Switching a Lead from `adjutant-acp` (agy) to `adjutant-native` (google)

1. **Provision the key file** as described above. It is mounted read-only below at `/run/secrets/gemini-api-key`.
2. **Hive runtime.** `adjutant-native` checks that the agent's Hive runtime matches `ADJUTANT_EXPECTED_RUNTIME`
   (when unset: any of `adjutant-native`, `native`, `adjutant-openai` or `openai`). If the agent is registered
   with runtime `agy` or `acp`, do one of these:
   - change the agent's Hive runtime to `openai` (or `native` once Hive knows that name); or
   - set `ADJUTANT_EXPECTED_RUNTIME` to the current value, which is temporary and keeps a later rollback trivial.

   Otherwise the runner exits `2` with a runtime-mismatch error.
3. **Swap the container.** Keep the agent's identity, Sharkfin credentials, `/state` and `/workspace` mounts, and
   mTLS/Hive/Flow env. Then make these changes:
   - change the image;
   - drop the ACP-only variables (`ADJUTANT_ACP_MODE`, `ADJUTANT_ACP_BIN`, `ADJUTANT_GEMINI_DIR`,
     `ADJUTANT_GEMINI_TOKEN_FILE`, `ADJUTANT_AUTH_SENTINEL`, …);
   - add the following block:

```sh
# image
ghcr.io/work-fort/adjutant-native:<release-tag>

# env
ADJUTANT_PROVIDER=google
ADJUTANT_OPENAI_MODEL=gemini-4-neon
ADJUTANT_OPENAI_API_KEY_FILE=/run/secrets/gemini-api-key
ADJUTANT_CONTEXT_WINDOW=200000
ADJUTANT_EXPECTED_RUNTIME=openai          # or the agent's current Hive runtime, see step 2
ADJUTANT_AGENT_NAME=<lead name>           # only when running without HIVE_URL
# optional
# ADJUTANT_OPENAI_BASE_URL=https://generativelanguage.googleapis.com/v1beta/openai   (default)
# ADJUTANT_REASONING_BUDGET_TOKENS=4096   (→ reasoning_effort=medium)
# ADJUTANT_LLM_MAX_RETRIES=4
# ADJUTANT_LLM_RETRY_MAX_DELAY=60s

# mounts (unchanged plus the key)
/state       (rw)
/workspace   (rw)
/run/secrets/gemini-api-key  (ro, 0600)
```

   For example, with Docker or Podman:

```sh
docker run -d --name <lead> \
  -v <state-volume>:/state -v <workspace-volume>:/workspace \
  -v /srv/secrets/gemini-api-key:/run/secrets/gemini-api-key:ro \
  -e ADJUTANT_PROVIDER=google \
  -e ADJUTANT_OPENAI_MODEL=gemini-4-neon \
  -e ADJUTANT_OPENAI_API_KEY_FILE=/run/secrets/gemini-api-key \
  -e ADJUTANT_CONTEXT_WINDOW=200000 \
  <existing HIVE_*, SHARKFIN_*, FLOW_*, ADJUTANT_TLS_* env> \
  ghcr.io/work-fort/adjutant-native:<release-tag>
```

4. **Verify.** The log shows `bootstrapped as <name> (provider=google, model=gemini-4-neon, …)`. Send the Lead a
   Sharkfin message that needs a tool call, and check that it replies.

Conversation state does not carry over. ACP sessions live inside `agy`, while `adjutant-native` keeps its history in
memory, so the Lead starts fresh with its Hive provisioning and memory. The Sharkfin watch cursor under `/state` is
shared, so messages are not replayed.

Before the switch, you can optionally run the live check from a machine that has the key:

```sh
ADJUTANT_GOOGLE_API_KEY_FILE=/srv/secrets/gemini-api-key mise run native:smoke-gemini
```

The smoke test uses `gemini-3.5-flash-lite` unless `ADJUTANT_OPENAI_MODEL` is set; set it to the model you plan to
deploy (for example `ADJUTANT_OPENAI_MODEL=gemini-4-neon`) to check that exact model.

## Rollback

1. Stop the `adjutant-native` container.
2. Start the previous `adjutant-acp` container definition with its original image tag, `ADJUTANT_ACP_MODE=agy`,
   `/state/gemini` and the tools mount unchanged. The `agy` OAuth tokens in `/state/gemini` are never touched by
   `adjutant-native`.
3. If you changed the agent's Hive runtime in step 2, change it back. If you only set `ADJUTANT_EXPECTED_RUNTIME`,
   there is nothing to undo.
4. Optionally remove the Gemini key file once it is no longer needed.

## Values of `ADJUTANT_PROVIDER`

| Value | Meaning |
|---|---|
| *(unset)*, `openai-compatible`, `openai` (alias) | Generic OpenAI-compatible endpoint (default; `ADJUTANT_NATIVE_BASE_URL` or `ADJUTANT_OPENAI_BASE_URL` required) |
| `google` | Gemini API preset (this document) |
| `anthropic`, `github-copilot` | Reserved for native providers. Rejected with a clear message (exit `2`) until those slices land |
| anything else | Config error, exit `2` |

These values match the Sharkfin agent-metadata `provider` contract (`anthropic` \| `google` \| `openai-compatible`
\| `github-copilot`).
