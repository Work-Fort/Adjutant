<!-- SPDX-License-Identifier: Apache-2.0 -->

# Provider Terms of Service Compliance Log

**Last verified:** 2026-12-12
**Status:** Engineering summary of published provider terms for Adjutant deployments (not legal advice; re-verify primary URLs periodically and before adding new auth modes or providers).

## Verified Terms Summary (as of 2026-12-12)

| Provider / Runtime | Primary Sources | Effective / Retrieved Date | Permitted in Adjutant | Restricted / Prohibited |
|---|---|---|---|---|
| **Anthropic — Claude Code / `claude-agent-acp` (`claude-agent-sdk`)** | [`code.claude.com/docs/en/legal-and-compliance`](https://code.claude.com/docs/en/legal-and-compliance)<br>[`anthropic.com/legal/consumer-terms`](https://www.anthropic.com/legal/consumer-terms)<br>[`anthropic.com/legal/commercial-terms`](https://www.anthropic.com/legal/commercial-terms)<br>[`anthropic.com/legal/aup`](https://www.anthropic.com/legal/aup) | Consumer Terms effective `2025-10-08`; Commercial Terms effective `2025-06-17`; Compliance docs retrieved `2026-12-12` | Customer-managed **Claude Console API keys** (`ANTHROPIC_API_KEY_FILE`) or 3P inference credentials (Amazon Bedrock, Google Vertex AI, Microsoft Foundry) for Agent SDK / automated workflows; unmodified `claude` CLI signed in directly by its own authorized user under their own plan | Reusing consumer subscription OAuth credentials (`sk-ant-oat...`, Free/Pro/Max/Ultra) inside Agent SDK / third-party agent harnesses or custom workflows; collecting, storing, pooling, intermediating, or reselling another user's OAuth session or Claude usage; modifying the `claude` binary or stripping auth methods |
| **Google Antigravity (`agy`)** | [`antigravity.google/terms/`](https://antigravity.google/terms/) | Retrieved `2026-12-12` (no separate effective-date stamp published on the terms page; updated since the `2026-11-23` CLI copy) | Running the **unmodified** Antigravity CLI/harness through supported interfaces: wrapping via **Agent Client Protocol (ACP)** (`adjutant-acp`), headless CLI mode (`agy -p`), or calling as a subagent/tool from another harness under one user's own account | Extracting `antigravity-oauth-token` / OAuth credentials for non-Antigravity third-party loops; modifying/bypassing the Antigravity runtime or turning it into a raw model proxy; sharing, pooling, or reselling an individual seat across multiple users |
| **Self-hosted OpenAI-compatible inference (`adjutant-openai`)** | Operator-hosted model weights & inference endpoint | — | Automated, isolated, multi-agent, and untrusted-input sandboxes (`bash` tool loop + KV-preserving self-compaction) | Subject only to the chosen open model weights license and internal infrastructure policy |

## Adjutant Engineering Guardrails

1. **No proxying of subscription OAuth:** Never interpose a credential proxy in front of Anthropic or Google consumer OAuth sessions. Use direct CLI execution against supported interfaces (`agy acp --stdio` for Antigravity) or explicit API keys (`ANTHROPIC_API_KEY_FILE` for `claude-agent-acp`).
2. **Enforce OAuth-free `ANTHROPIC_API_KEY` (`acp/`):** `acp/internal/config/config.go` rejects `sk-ant-oat` subscription tokens in `ANTHROPIC_API_KEY` / `ANTHROPIC_API_KEY_FILE` so Agent SDK (`claude-agent-acp`) deployments authenticate via Console API keys (or explicit interactive user sign-in inside unmodified `claude` where applicable).
3. **Unmodified proprietary binaries via runtime mount (`tools-updater/`):** `adjutant-tools-updater` installs official upstream artifacts (`agy`, `claude`, `@agentclientprotocol/claude-agent-acp`) at runtime into `$ADJUTANT_TOOLS_DIR` (`/opt/workfort/tools`) without modifying the binaries or redistributing them inside public GHCR images.
4. **No cross-user seat pooling:** Individual subscriptions stay bound to a single human operator's authorized instances; multi-user or automated/untrusted agent pools use dedicated API keys or self-hosted `adjutant-openai` inference.
5. **Data-handling awareness (`agy` consumer tier):** Google Antigravity consumer terms state that Interactions may be reviewed/used for ML improvement unless disabled in settings (and third-party models under consumer Antigravity require telemetry with 30-day safety retention, ineligible for Zero Data Retention). Keep sensitive credentials out of prompts and use commercial/Enterprise API tiers where ZDR is required.

## Ongoing Compliance Review Cadence

- **Before every new runtime preset, proxy, or auth mode:** Re-fetch the provider legal/compliance URLs above, verify whether wording or effective dates changed, and update **Last verified** + table entries in this file.
- **Periodic review:** Re-check `code.claude.com/docs/en/legal-and-compliance.md`, `anthropic.com/legal/{consumer,commercial}-terms`, and `antigravity.google/terms/` at least monthly (and whenever upgrading `claude` / `@agentclientprotocol/claude-agent-acp` / `agy`).
