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
- Immediate failure on HTTP `401` and `ErrRuntimeMismatch` (exit `2`) when `agent.runtime` is not an accepted runtime.
  - `adjutant-openai`: accepts `ADJUTANT_EXPECTED_RUNTIME` (default `openai`).
  - `adjutant-acp`: an explicit `ADJUTANT_EXPECTED_RUNTIME` is matched exactly. When it is unset, `acp` plus the runtimes native to `ADJUTANT_ACP_MODE` are accepted: `agy` mode accepts `acp`, `agy` and `antigravity`; `claude` / `claude-agent-acp` mode accepts `acp`, `claude` and `claude-agent-acp`. This lets Hive records name the concrete agent (e.g. Neon leads with `runtime: "agy"` matching `bp_team_lead_neon`) without tripping exit `2`.
- Automatic fallback to `GET /v1/agents/me` (with a logged warning) if `/v1/agents/me/provisioning` returns `403 Forbidden` (e.g., keys missing `role:read` or `memory:read`) or `404 Not Found` (older Hive servers).

JSON decoding matches Hive's wire schema verbatim (`agent` (including optional `provider`, Hive `v0.12.0`+), `current_assignment` and `base_prompts` in `snake_case`, `Document` fields in PascalCase `ID`, `Kind`, `Title`, `Content`, `RoleID`, `AgentID`, `CreatedAt`, `UpdatedAt`). `team_memory` (Hive `v0.19.0`+) is a list of the same `Document` with optional `TeamID`, `AuthorID` and `UpdatedBy`. `org_memory` (Kind `org_memory`) and `project_memory` (Kind `project_memory`, plus `ProjectID`) use the same shape, newest first, and are omitted when empty; `agent.project` names the agent's project when it has one.

### 2. Native Prompt Composition & Memory Cap

`FormatProvisioning(resp, budget)` builds a markdown bundle only when non-empty provisioning content exists:
0. **`## Base Prompts`** (Hive `v0.12.0`+ `base_prompts`, e.g. `bp_global_bounded`, `bp_team_lead_neon`): rendered first so global and runtime guardrails sit directly after `bootstrap.md`. Entries are sorted stably by `(priority ASC, name ASC)`, blank-content entries are skipped, and each renders as `### <name> (<id>)` followed by its trimmed content. Absent or `null` `base_prompts` (older Hive, `/v1/agents/me` fallback) render nothing. Hive also sends team prompts here, with priorities above every system prompt, so they sort last.
1. **`## Current Assignment`** (when `current_assignment != nil`): `Role`, `Project`, `Workflow ID`, and `Lease Expires` (RFC3339 UTC).
2. **`## Role Instructions`**: sorts role groups stably by `Priority` ascending (lowest integer first) and walks each `Chain` in **reverse (root-to-leaf)** order so base principles precede leaf overrides.
3. **`## Organization Memory`** (`org_memory`): the documents shared by the whole organization, in Hive's order, up to `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` (default `8192`; `<= 0` means unlimited), rendered like team memory. Absent, `null` or empty renders nothing.
4. **`## Team Memory`** (Hive `v0.19.0`+ `team_memory`): the documents shared by the agent's team, in Hive's order (most recently updated first), up to `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES` (default `8192`; `<= 0` means unlimited). Each entry shows its author, update time, and last editor when that is someone else, as Hive agent IDs. Overflow is listed as for agent memory. Absent, `null` or empty renders nothing.
5. **`## Project Memory`** (`project_memory`), headed `## Project Memory (<project>)` when `agent.project` is set: the documents shared by the agent's project, in Hive's order, up to `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES` (default `8192`; `<= 0` means unlimited), rendered like team memory. Absent, `null` or empty renders nothing.
6. **`## Agent Memory`**: includes full `### <title> (<id>)` sections up to `ADJUTANT_HIVE_MEMORY_MAX_BYTES` (default `16384`; `<= 0` means unlimited). Any remaining documents appear in a compact `### Additional Memory` index listing `- <title> (id: <id>) — run \`hive memory get <id>\``.

Hive `v0.53.0`+ leaves documents with `load: reference` out and sends their number per level in `reference_counts` (`org`, `team`, `project`, `memory`). A count above 0 adds a last line to that level's section, outside its byte budget, with the `hive memory search <words> --level <level>` command. The section is then rendered even without other documents.

Hive sends `memory_disabled: true` when memory is off for the agent's team or project (Hive wi_22a222cb). `FormatProvisioning` then renders no memory sections and no reference document lines, and both runtimes pass the bootstrap prompt through `hive.StripMemoryGuidance`, which drops every line naming `hive memory`. A missing or `false` field changes nothing.

Both runtimes compose:

```text
Agent identity: <agentName>

<bootstrap.md>

---

<formatted provisioning>
```

When `HIVE_URL` is unset or provisioning returns no base prompt, assignment, role or memory content, the output matches standalone `bootstrap.md` behavior unchanged.

### 3. KV-Cache-Safe Refresh Boundaries

- **`adjutant-openai`:** `Runner.Compact` preserves `r.history[0]` for the compaction LLM request so the prompt prefix stays KV-cacheable, then calls an injected `SystemPromptRefresher` right after `Compact` builds `newHistory` to swap `newHistory[0]` cleanly for subsequent turns (keeping the existing system prompt on error).
- **`adjutant-acp`:** Tracks ACP session starts (`sessionStarts`). Fresh session restarts (not the initial boot session already hydrated) perform a best-effort 2-attempt `FetchProvisioning` refresh before building the new session's first `session/prompt` preamble. One-shot Flow worker mode (`FLOW_WORK_ITEM_ID`) composes its worker preamble with the same `FormatProvisioning` output, so workers also receive `base_prompts`.
- Both refresh paths re-run `FormatProvisioning`, so updated `base_prompts` take effect at the next boundary without a restart.

### 4. Bundled CLI Updates

Both `openai/Dockerfile` and `acp/Dockerfile` bump bundled CLIs to `ghcr.io/work-fort/sharkfin:v0.42.2` and `ghcr.io/work-fort/hive:v0.11.2` (later `hive:v0.12.0` for `base_prompts`).
