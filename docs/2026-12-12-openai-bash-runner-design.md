# Design: Minimal Bash-First OpenAI-Compatible Runner (`openai/`)

Status: **Stage 1 Design — active implementation.**

## Goal & Philosophy

Ship a self-contained, cluster-native Go runtime (`openai/`, image `ghcr.io/work-fort/adjutant-openai`) that connects OpenAI-compatible local or proxied inference directly to Sharkfin and Git repositories inside containers/VMs with zero inner `bwrap` and minimal scaffolding.

- **Bash as the primary interface:** The container ships self-documenting CLI tools (`sharkfin`, `hive`, `git`, `mise`, `jq`, `curl`) directly on `PATH`. The model uses a single `bash` tool rather than a large wrapper harness.
- **Container/VM isolation boundary:** Outer container/VM boundaries and egress rules isolate untrusted or research models instead of nested `bwrap`.
- **Zero idle LLM burn:** Between bursts, the process blocks on `sharkfin watch --once --burst 3s` and only calls the LLM when messages arrive.

## Auth & Secret Hygiene (Zero Secrets in `argv`)

- **OpenAI-compatible endpoint:** `ADJUTANT_OPENAI_BASE_URL` (e.g., `http://host:port/v1` or `https://...`), `ADJUTANT_OPENAI_MODEL`, `ADJUTANT_OPENAI_API_KEY_FILE` (`0600`, preferred) or `ADJUTANT_OPENAI_API_KEY` (optional for keyless local endpoints or proxies), plus optional mTLS (`ADJUTANT_OPENAI_TLS_CERT`, `ADJUTANT_OPENAI_TLS_KEY`, `ADJUTANT_OPENAI_TLS_CA` with fallback to `ADJUTANT_TLS_*`). For untrusted/research models, keep upstream provider keys outside the sandbox behind a proxy bound to per-sandbox identity/token.
- **Sharkfin:** Standard CLI pass-through via mTLS (`SHARKFIN_DAEMON=https://...`, `SHARKFIN_CLIENT_CERT`, `SHARKFIN_CLIENT_KEY`, `SHARKFIN_CA_CERT`) or `0600` credentials files (`SHARKFIN_CREDENTIALS_FILE`, `SHARKFIN_TOKEN_FILE`, or `.sharkfin/`). Watch resume state persists under `ADJUTANT_STATE_DIR/sharkfin-watch.state`.
- **Hive (optional):** When `HIVE_URL` is configured, authenticate via mTLS (`HIVE_CLIENT_CERT`, `HIVE_CLIENT_KEY`, `HIVE_CA_CERT`) or `HIVE_TOKEN_FILE` / `HIVE_TOKEN`. Startup retries `GET /v1/agents/me` up to `ADJUTANT_HIVE_RETRY_ATTEMPTS` (default `10`) every `ADJUTANT_HIVE_RETRY_INTERVAL` (default `2s`) to tolerate cold-start DNS races, then checks `Runtime == "openai"` (exits `2` on mismatch).
- **Git / GitHub:** `GIT_TERMINAL_PROMPT=0` and `GIT_CONFIG_NOSYSTEM=1` prevent headless auth hangs. Supports a mounted single-repo SSH deploy key (`ADJUTANT_GIT_SSH_KEY_FILE`, `BatchMode=yes`) or a `0600` token file (`ADJUTANT_GIT_TOKEN_FILE`) wired via a file-reading `GIT_ASKPASS` helper — never tokens in URLs or `argv`.

## KV-Preserving Client-Side Self-Compaction

Local OpenAI-compatible servers lack server-side compaction, so the Go loop implements empirical KV-cache-friendly self-compaction:

- **Prefix-cache preservation:** Every normal and compaction request sends the **same model, system prompt, and `tools` array** (`[bash, record_summary]`) with `tool_choice: "auto"` and thinking enabled, keeping the prompt prefix cache intact across turns and compactions.
- **Bounded thinking budgets:** Normal turns send `reasoning_budget_tokens` (`ADJUTANT_REASONING_BUDGET_TOKENS`, default `4096`; omitted when `0`). Compaction requests send `ADJUTANT_COMPACT_REASONING_BUDGET_TOKENS` (default `512`) so thinking stays enabled (preserving KV cache) while cutting compaction latency.
- **Proactive + reactive triggers:** Compaction triggers before a turn when prompt usage (reported `prompt_tokens` or character heuristic) reaches `ADJUTANT_COMPACT_THRESHOLD` (default `0.75`) of `ADJUTANT_CONTEXT_WINDOW` (default `102400`), or reactively once on `ErrContextOverflow` (HTTP 400/413 context-length errors). A second overflow after compaction fails fast rather than looping.
- **Compaction details:**
  - Older tool results in the history passed to compaction use the placeholder `"result shown after the summary"` (never `"result removed..."`) so the model does not re-execute the prior step.
  - Accepts `record_summary` tool arguments **or** falls back to assistant prose if a backend ignores tool invocation during compaction.
  - If the summary exceeds `ADJUTANT_COMPACT_MAX_BYTES` (default `8192`), sends one `COMPACT_RETRY_SHORTER` prompt requesting a tighter summary before falling back to hard truncation.

## Packaging & Runtime Profile

- **Image (`openai/Dockerfile`):** `debian:bookworm-slim` (`linux/amd64`, `linux/arm64`) with static Go binary `/usr/local/bin/adjutant-openai` (`CGO_ENABLED=0`), `sharkfin` (`v0.33.0`), `hive` (`v0.10.1`), `bash`, `git`, `curl`, `jq`, `openssh-client`, `ca-certificates`, `mise`, and `/opt/workfort/tools/bin` on `PATH`.
- **Network & storage:** Zero inbound listening ports; outbound HTTPS/WSS/SSH only to configured Sharkfin, optional Hive, OpenAI-compatible inference endpoint, and Git remote. Optional writable `/state` volume for watch cursor state.
