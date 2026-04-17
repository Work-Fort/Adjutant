# Design: per-agent Claude credentials, persistent drive, Virgil-managed auth

Status: **Design — not yet implemented.**
Dependencies: Hive `auth_state` field + `POST /v1/agents/me/auth-state` endpoint; Nexus drive-per-agent convention; Scope terminal access to agent VMs.

## Problem

Adjutant agents authenticate to Anthropic's API via Claude Code's OAuth
credentials (`/root/.claude/.credentials.json`). Today we cheated the
proof-of-concept by replicating one developer's credentials across all three
agent VMs. That cannot ship:

- Anthropic rotates the refresh token on each use. Only one instance
  wins the refresh race — the others 401, can't recover, and their next
  refresh also 401s because the old refresh token is already consumed.
- Multi-agent deployments cannot share a single OAuth session, period.

`claude setup-token` would produce a long-lived token, but it bills against
Anthropic "extra usage" rather than the Claude subscription. Not viable for
subscription-backed deployments.

## Design target

Each agent has its own OAuth session, provisioned interactively via a human
`/login` flow inside the agent VM, persisted on a per-agent Nexus drive that
survives image upgrades.

### Three orthogonal concerns

| Concern | Persistence | Source of truth |
|---|---|---|
| Container image | Ephemeral, fungible | adjutant repo (`adjutant-claude-cli:local`) |
| Passport API token | Durable (VM env var) | Passport (`ADJUTANT_TOKEN`) |
| Anthropic credentials | Durable (mounted drive) | Each agent's own OAuth session |

Image upgrades become: `vm delete` + `vm create --image <new>` + reattach the
credentials drive. No re-login required.

### Drive layout

One drive per agent, name `<agent-name>-claude`, mounted at `/root/.claude/`
inside the container. Shadows the dir entirely — nothing from the image side
in `/root/.claude/` is worth keeping. Contains:

```
/root/.claude/
  .credentials.json     # OAuth access + refresh tokens (this agent's session)
  settings.json         # Claude CLI settings (model, etc. — image writes, persists)
  projects/             # Claude's local state dir (harmless to persist)
```

### Entrypoint flow

Entrypoint runs through provisioning steps before exec'ing `agent-loop`:

1. **Validate token & fetch identity** — `GET /v1/agents/me` (as today),
   with a bounded retry to handle CoreDNS race.
2. **Runtime gate** — exit 2 if Hive says runtime != `claude-cli`.
3. **Credential check.**
   - If `/root/.claude/.credentials.json` exists:
     - `POST /v1/agents/me/auth-state` with `{"state": "ready"}`.
     - Write `.claude.json` (MCP config) and exec `agent-loop`.
   - If missing:
     - `POST /v1/agents/me/auth-state` with `{"state": "pending-auth"}`.
     - Enter a poll loop: sleep N seconds, re-check file. When it
       appears, transition to `ready` and exec the loop.

The wait-loop is responsible for the "Virgil / human logged me in" transition.
No signals, no file watchers — just a polling check on the filesystem since
the login is a slow human-scale action.

### Human/Virgil login flow

With the agent VM parked in `pending-auth`:

1. Virgil (or a human) queries Hive: list agents where `auth_state = pending-auth`.
2. Pick an agent. Open a terminal into its VM via Scope's `vm_exec`-backed console.
3. Run `claude` and follow the `/login` prompts — OAuth device flow, browser, done.
4. `.credentials.json` lands on the mounted drive. Entrypoint's next poll
   picks it up, transitions Hive to `ready`, and exec's the loop.

From the agent's perspective nothing is signalled — it just wakes up one
iteration and finds the file there. That simplicity is intentional.

## Hive changes needed

### New enum field on Agent

`auth_state: "pending-auth" | "expired" | "ready"`

These describe *why the agent isn't serving* (plus `ready` for "it is").
"Provisioning" is the umbrella phase, not a state — once you're inside
provisioning, the state describes what's blocking, not that it's happening.

- `pending-auth` — drive empty or credentials missing; needs human/Virgil
  `/login` via Scope terminal.
- `expired` — credentials were valid but Claude has since rejected them.
  Typically: refresh didn't happen in time, or the session was revoked
  upstream. Same recovery path as `pending-auth`.
- `ready` — credentials present and accepted; agent is serving.

Additional lifecycle states can be added later if the distinction becomes
useful (e.g. `image-pulling`). Do not add speculative states now.

### New endpoint

`POST /v1/agents/me/auth-state`

Body: `{"state": "pending-auth" | "expired" | "ready"}`.

Authz: agent reporting its own status, scoped to the calling token's
identity. Locking this down to a single narrow action is why it's a
dedicated endpoint rather than a field on the full `PUT /v1/agents/:id`
(which requires broader privileges).

### Hive listing filter

Virgil needs: list agents in some state. Either add `?auth_state=pending-auth`
to `GET /v1/agents` or expose a dedicated `/v1/agents?filter=pending-auth`
pattern. Either way it's a single new query parameter.

## Virgil implications

Virgil is the operator-facing agent responsible for platform-level work
including agent lifecycle. When he sees an agent in `pending-auth` in Hive,
that's his signal to either:

- Prompt a human (via Sharkfin) to click the login link.
- If he's authorized to do so, shell into the VM via Scope's terminal and
  drive the login flow himself (he'd need credentials of his own to do this).

What Virgil's MCP surface actually needs:

- Hive: list agents filtered by `auth_state`, plus a way to request a
  credential refresh (probably by rebooting the VM, which re-enters the
  pending-auth poll if credentials are expired).
- Scope: open a terminal to an agent VM.
- Sharkfin: post to an ops channel when he needs human intervention.

The agent's own Sharkfin/Hive MCPs are inert during `pending-auth` — no
Passport token means auth fails. The status signal goes out *to* Hive from
the entrypoint, not from the agent's claude session. Virgil reads Hive state,
not Sharkfin messages from pre-provisioned agents.

## Open questions

- **What triggers the `expired` transition?** The entrypoint only runs at
  boot; `claude` in the loop is what would see a 401. Needs a path for
  the loop to report back to Hive (or for the entrypoint to re-verify
  credentials before each `claude` invocation — cheap, possibly sufficient).
- **Can Virgil drive the device-auth flow programmatically?** If the
  OAuth device flow URL can be captured and surfaced to a human via
  Sharkfin, the VM terminal becomes optional and the whole thing can be
  done over chat.
- **Migration path for the existing 3 agent VMs.** They share one set of
  credentials today. Cutover plan: create one drive per agent, stop each,
  recreate attaching the new drive, `claude /login` in each via Scope
  terminal. Keep track so tokens don't go stale in parallel during the
  cutover.
