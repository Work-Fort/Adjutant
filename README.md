# Adjutant

Container images for WorkFort agents.

An *adjutant* is whatever is running inside an agent VM: the thing that holds the identity token, reads its role from Hive, and acts on Sharkfin messages. This repo ships one or more runtime **variants** — each a self-contained image build under its own folder — so the contract (token in, Hive-driven behavior out) can stay the same while the local implementation evolves.

## Variants

| Folder | Image | Status | Notes |
|---|---|---|---|
| [`openai/`](openai/) | `ghcr.io/work-fort/adjutant-openai` | active | Static Go loop for OpenAI-compatible endpoints + Bash tools + KV-preserving self-compaction + `sharkfin watch`. |
| [`claude-cli/`](claude-cli/) | `ghcr.io/work-fort/adjutant-claude-cli` | current | Alpine + Claude Code CLI + Sharkfin/Hive MCP bridges + a small shell loop around `wait_for_messages`. |
| `acp/` (Stage 2) | `ghcr.io/work-fort/adjutant-acp` | planned | Minimal Go ACP supervisor for `agy acp` / `claude-agent-acp` over stdio JSON-RPC + Bash tools. |

Each variant has its own `README.md` with image-specific details. The core runtime contract is shared — see below.

## Runtime contract

Every adjutant variant accepts the same environment:

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ADJUTANT_TOKEN` | yes | — | Passport API key. The agent's identity is resolved from this by Hive (`get_provisioning`) on every iteration. Used for both Sharkfin and Hive bridge auth. |
| `ADJUTANT_SHARKFIN_DAEMON` | no | `sharkfin.nexus:16000` | Sharkfin daemon host:port. |
| `ADJUTANT_HIVE_HOST` | no | `hive.nexus` | Hive host. |
| `ADJUTANT_HIVE_PORT` | no | `17000` | Hive port. |

The token is passed to bridges via env vars (`SHARKFIN_API_KEY`, `HIVE_PASSPORT_TOKEN`), never via argv.

Claude Code credentials (for variants that use the Claude CLI) must be mounted at `/root/.claude/.credentials.json`.

## Building

Each variant has its own mise task under `.mise/tasks/<variant>/`:

```sh
mise run claude-cli:build      # build the image locally
mise run claude-cli:import     # import into Nexus's containerd namespace
```

`claude-cli` pulls the Sharkfin and Hive MCP bridge binaries directly from their GHCR container images during `docker build`. Override either source image if needed:

```sh
SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.28.0 \
HIVE_IMAGE=ghcr.io/work-fort/hive:v0.7.0 \
mise run claude-cli:build
```

## Running on Nexus

VM name is the operator-visible label; the agent's in-chat name comes from Hive.

```sh
nexusctl vm create agent-1 \
  --image docker.io/library/adjutant-claude-cli:local \
  --restart-policy always \
  --env ADJUTANT_TOKEN="$(cat /tmp/wf-bin/tokens/agent-1)"
nexusctl vm start agent-1
```

Mount Claude credentials however your runtime supports it (drive, provision file, or future image bake-in).
