# OpenAI-compatible providers (`adjutant-native`, `ADJUTANT_PROVIDER=openai-compatible`)

`adjutant-native` talks to any endpoint that serves OpenAI Chat Completions (`POST <base>/chat/completions`, SSE
streaming, `tools`). This page collects per-provider settings for hosted endpoints. For Gemini, use the
`google` preset instead: see [gemini-api-mode.md](gemini-api-mode.md).

OpenAI itself (`api.openai.com`) uses the Responses API by default instead: see
[`responses-loop`](../native/README.md#openai-responses-api-harnessresponses-loop). Set `ADJUTANT_HARNESS` to choose.

xAI (Grok) has its own provider, `xai`: see [Provider `xai`](../native/README.md#provider-xai).

A ChatGPT plan (no API key) uses its own provider, `openai-chatgpt`: see
[Provider `openai-chatgpt`](../native/README.md#provider-openai-chatgpt). It always uses `https://api.openai.com/v1`
and `responses-loop`, refuses a `base_url`, `extra_body`, `temperature`, `top_p`, `max_output_tokens` and
`echo_reasoning_content`, and never sends an OpenAI API key.

The general rules are the same for every provider:

- The runner appends `/chat/completions` (or `/responses`) to `ADJUTANT_OPENAI_BASE_URL`, so set the base URL
  **without** that suffix.
- Put the API key in **one `0600` file**, mounted read-only, and point `ADJUTANT_OPENAI_API_KEY_FILE` at it. Never pass
  the key in an env value, on a command line, in a URL, or in a Flow template.
- Set `ADJUTANT_OPENAI_MODEL` explicitly. It takes precedence over the model configured in Hive.

## `reasoning_content` echo (`ADJUTANT_OPENAI_ECHO_REASONING_CONTENT`)

Thinking models stream their reasoning in a non-standard `reasoning_content` field. The runner always keeps it in its
in-memory history. Whether it is **sent back** on later requests is controlled by
`ADJUTANT_OPENAI_ECHO_REASONING_CONTENT` (default `false`):

| Endpoint / model | Setting | Why |
|---|---|---|
| Kimi K2 thinking (Moonshot, Novita, other hosts) | `true` | Moonshot's thinking-model guide requires the complete assistant message, including `reasoning_content`, to be passed back in tool-call loops and multi-turn conversations. Without it the model loses its chain of thought between tool steps. |
| DeepSeek `deepseek-reasoner` (R1) | `false` | Documented to return HTTP 400 when `reasoning_content` appears in input messages. |
| Strict-schema gateways (e.g. Mistral-style `extra_forbidden` validation) | `false` | Unknown message fields are rejected. |
| Local vLLM / llama.cpp / Ollama | either | Extra message fields are ignored; leave it `false` unless the model's chat template uses past reasoning. |
| `ADJUTANT_PROVIDER=google` | `false` | Gemini carries its reasoning state in `extra_content.google.thought_signature`, which is always echoed. |

When the echo is off, `reasoning_content` is stripped from the outgoing request only (normal turns and compaction
requests alike); the runner's in-memory history is not changed. Invalid values (anything `strconv.ParseBool` rejects) are a config error.

> **Behaviour change:** before this setting existed, `reasoning_content` was echoed for every provider. Deployments
> that relied on that (for example a Kimi K2 thinking model with tool calls) must set
> `ADJUTANT_OPENAI_ECHO_REASONING_CONTENT=true`.

## Reasoning effort and budget

`reasoning_budget_tokens` is not part of OpenAI's API. The runner sends it only to endpoints other than OpenAI and Azure
OpenAI (and not for provider `xai`), and only when no effort is set. To control reasoning on OpenAI, or on any endpoint that takes the standard
`reasoning_effort`, set the effort:

```sh
ADJUTANT_PROVIDER=openai-compatible
ADJUTANT_OPENAI_BASE_URL=https://api.openai.com/v1
ADJUTANT_REASONING_EFFORT=medium          # normal turns; unset = the model's default
ADJUTANT_COMPACT_REASONING_EFFORT=low     # compaction and handoff summaries; unset = the model's default
```

The names are `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max`. Each model accepts a subset
([OpenAI's reasoning guide](https://developers.openai.com/api/docs/guides/reasoning)); the runner sends the name
unchanged and does not convert a budget into an effort. In Hive, use `settings.reasoning_effort` and
`settings.compact_reasoning_effort`. The full rules are in the
[runner README](../native/README.md#reasoning-effort-and-budget).

## Novita (Kimi K2)

[Novita](https://novita.ai/models/model-detail/moonshotai-kimi-k2-thinking) serves Moonshot's Kimi K2 models on an
OpenAI-compatible endpoint with bearer-key auth.

| Setting | Value |
|---|---|
| Base URL | `https://api.novita.ai/openai` (Novita's model page; the runner calls `https://api.novita.ai/openai/chat/completions`). Older Novita posts use `https://api.novita.ai/v3/openai`; prefer the URL above. |
| Key file | `/run/secrets/novita-api-key` (`0600`, read-only mount, key only) |
| Model (thinking, recommended) | `moonshotai/kimi-k2-thinking` |
| Model (non-thinking) | `moonshotai/kimi-k2-instruct` or `moonshotai/kimi-k2-0905`; the echo setting is harmless for these |
| Context | Check the window on the model page; keep `ADJUTANT_CONTEXT_WINDOW` below it and modest so compaction bounds per-turn cost |

### Env block

```sh
# image
ghcr.io/work-fort/adjutant-native:<release-tag>

# env
ADJUTANT_PROVIDER=openai-compatible
ADJUTANT_OPENAI_BASE_URL=https://api.novita.ai/openai
ADJUTANT_OPENAI_MODEL=moonshotai/kimi-k2-thinking
ADJUTANT_OPENAI_API_KEY_FILE=/run/secrets/novita-api-key
ADJUTANT_OPENAI_ECHO_REASONING_CONTENT=true   # required for Kimi K2 thinking tool-call turns
ADJUTANT_CONTEXT_WINDOW=200000
ADJUTANT_EXPECTED_RUNTIME=openai              # or the agent's current Hive runtime
# optional
# ADJUTANT_REASONING_BUDGET_TOKENS=0          # Novita ignores the non-standard reasoning_budget_tokens; 0 omits it
# ADJUTANT_LLM_MAX_RETRIES=4
# ADJUTANT_LLM_RETRY_MAX_DELAY=60s

# mounts
/state                          (rw)
/workspace                      (rw)
/run/secrets/novita-api-key     (ro, 0600)
```

Provision the key file from your secret store without putting the key on a command line:

```sh
install -m 0600 /dev/stdin /srv/secrets/novita-api-key <<<"$KEY_FROM_YOUR_SECRET_STORE"
```

### Checking the endpoint

List the models your key can use without putting the key on curl's argv (the `printf` builtin is not exec'd, and
`mktemp` creates the header file with mode `0600`):

```sh
hdr=$(mktemp) && trap 'rm -f "$hdr"' EXIT
printf 'Authorization: Bearer %s\n' "$(tr -d '[:space:]' </run/secrets/novita-api-key)" >"$hdr"
curl -s -H @"$hdr" https://api.novita.ai/openai/models | jq -r '.data[].id' | grep -i kimi
```

After the swap, the log shows `bootstrapped as <name> (provider=openai-compatible, model=moonshotai/kimi-k2-thinking, …)`.
Send the agent a Sharkfin message that needs at least two tool calls in a row, and check that it finishes the task;
a model that loses its reasoning between steps tends to repeat the first call.

### Rate limits

HTTP `429`/`503` responses are retried with the shared backoff policy (`ADJUTANT_LLM_MAX_RETRIES`,
`ADJUTANT_LLM_RETRY_MAX_DELAY`). Once retries are exhausted, the runner posts one quota notice to the requesting
channel or DM (once per outage, and at most once per channel every 15 minutes). It keeps the messages and tries again by
itself, after waits of 30 seconds up to 5 minutes.
