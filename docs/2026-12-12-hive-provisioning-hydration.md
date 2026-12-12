<!-- SPDX-License-Identifier: Apache-2.0 -->

# Hive Provisioning & Role/Memory Hydration (`v0.6.0`)

**Date:** 2026-12-12
**Scope:** `openai/` (`adjutant-openai`) and `acp/` (`adjutant-acp`)
**Depends on:** `hive:v0.11.2`, `sharkfin:v0.42.2`

## Problem

In `v0.5.x`, both `adjutant-openai` and `adjutant-acp` queried `GET /v1/agents/me` only for `Name`, `Runtime`, and `Model`. Hive `v0.11.2` now resolves each agent's composed role inheritance chains, active workflow assignment, and personal memory documents via `GET /v1/agents/me/provisioning`. Without hydrating that payload at boot and refresh boundaries, agents start with only the static `/etc/adjutant/bootstrap.md` file and must discover their role instructions manually.

## Design

### 1. Provisioning Client with Scope-Safe Fallback

Both `openai/internal/hive` and `acp/internal/hive` add `FetchProvisioning` calling `GET <HIVE_URL>/v1/agents/me/provisioning` with:
- Existing TLS 1.3 mTLS (`HIVE_CLIENT_CERT` / `HIVE_CLIENT_KEY` / `HIVE_CA_CERT` or `ADJUTANT_TLS_*` fallback) and optional Bearer token (`HIVE_TOKEN_FILE` / `HIVE_TOKEN`).
- Bounded retry (`ADJUTANT_HIVE_RETRY_ATTEMPTS`, `ADJUTANT_HIVE_RETRY_INTERVAL`) on transport errors and HTTP `5xx`, plus a 4 MiB response body cap.
- Immediate failure on HTTP `401` and `ErrRuntimeMismatch` (exit `2`) when `ExpectedRuntime` is set and does not match `agent.runtime`.
- Automatic fallback to `GET /v1/agents/me` (with a logged warning) if `/v1/agents/me/provisioning` returns `403 Forbidden` (e.g., keys missing `role:read` or `memory:read`) or `404 Not Found` (older Hive servers).

JSON decoding matches Hive's wire schema verbatim (`agent` and `current_assignment` in `snake_case`, `Document` fields in PascalCase `ID`, `Kind`, `Title`, `Content`, `RoleID`, `AgentID`, `CreatedAt`, `UpdatedAt`).

### 2. Native Prompt Composition & Memory Cap

`FormatProvisioning(resp, maxMemoryBytes)` builds a markdown bundle only when non-empty provisioning content exists:
1. **`## Current Assignment`** (when `current_assignment != nil`): `Role`, `Project`, `Workflow ID`, and `Lease Expires` (RFC3339 UTC).
2. **`## Role Instructions`**: sorts role groups stably by `Priority` ascending (lowest integer first) and walks each `Chain` in **reverse (root-to-leaf)** order so base principles precede leaf overrides.
3. **`## Agent Memory`**: includes full `### <title> (<id>)` sections up to `ADJUTANT_HIVE_MEMORY_MAX_BYTES` (default `16384`; `<= 0` means unlimited). Any remaining documents appear in a compact `### Additional Memory` index listing `- <title> (id: <id>) — run \`hive memory get <id>\``.

Both runtimes compose:

```text
Agent identity: <agentName>

<bootstrap.md>

---

<formatted provisioning>
```

When `HIVE_URL` is unset or provisioning returns no role/memory content, the output matches standalone `bootstrap.md` behavior unchanged.

### 3. KV-Cache-Safe Refresh Boundaries

- **`adjutant-openai`:** `Runner.Compact` preserves `r.history[0]` for the compaction LLM request so the prompt prefix stays KV-cacheable, then calls an injected `SystemPromptRefresher` right after `Compact` builds `newHistory` to swap `newHistory[0]` cleanly for subsequent turns (keeping the existing system prompt on error).
- **`adjutant-acp`:** Tracks ACP session starts (`sessionStarts`). Fresh session restarts (not the initial boot session already hydrated) perform a best-effort 2-attempt `FetchProvisioning` refresh before building the new session's first `session/prompt` preamble.

### 4. Bundled CLI Updates

Both `openai/Dockerfile` and `acp/Dockerfile` bump bundled CLIs to `ghcr.io/work-fort/sharkfin:v0.42.2` and `ghcr.io/work-fort/hive:v0.11.2`.
