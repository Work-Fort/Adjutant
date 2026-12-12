# Adjutant

Container images for WorkFort agents.

An *adjutant* is whatever is running inside an agent VM: the thing that holds the identity token, reads its role from Hive, and acts on Sharkfin messages. This repo ships one or more runtime **variants** — each a self-contained image build under its own folder — so the contract (token in, Hive-driven behavior out) can stay the same while the local implementation evolves.

## Variants

| Folder | Image | Status | Notes |
|---|---|---|---|
| [`openai/`](openai/) | `ghcr.io/work-fort/adjutant-openai` | active | Static Go loop for OpenAI-compatible endpoints + Bash tools + KV-preserving self-compaction + `sharkfin watch`. |
| [`acp/`](acp/) | `ghcr.io/work-fort/adjutant-acp` | active | Minimal Go ACP supervisor for `agy acp` / stdio ACP agents + Bash tools + `pending-auth` gate. |
| [`claude-cli/`](claude-cli/) | `ghcr.io/work-fort/adjutant-claude-cli` | current | Alpine + Claude Code CLI + Sharkfin/Hive MCP bridges + a small shell loop around `wait_for_messages`. |

Each variant has its own `README.md` with image-specific details. The core runtime contract is shared — see below.

## Runtime contract

All variants prefer **TLS 1.3 mTLS** (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA` or per-service `SHARKFIN_*` / `HIVE_*` / `ADJUTANT_OPENAI_TLS_*`) with **mode-`0600` scoped key/file fallback** and **zero secrets in `argv`**. See [docs/deployment.md](docs/deployment.md) and each variant's `README.md` for full configuration details.

| Variable | Scope | Purpose |
|---|---|---|
| `ADJUTANT_TLS_CERT` / `_KEY` / `_CA` | shared | Fallback TLS 1.3 mTLS client cert, key, and CA PEM paths |
| `SHARKFIN_DAEMON`, `SHARKFIN_CLIENT_*`, `SHARKFIN_CREDENTIALS_FILE` | shared | Sharkfin daemon endpoint and mTLS or `0600` key auth |
| `HIVE_URL`, `HIVE_CLIENT_*`, `HIVE_TOKEN_FILE` | shared | Optional (`openai`/`acp`) or required (`claude-cli`) Hive auth |
| `ADJUTANT_GIT_REPO`, `ADJUTANT_GIT_SSH_KEY_FILE`, `ADJUTANT_GIT_TOKEN_FILE` | `openai` / `acp` | Non-interactive Git sync (`GIT_TERMINAL_PROMPT=0`) |

## Building

Each variant has its own mise task under `.mise/tasks/<variant>/`:

```sh
mise run claude-cli:build      # build the image locally
mise run claude-cli:import     # import into Nexus's containerd namespace
```

`claude-cli` pulls the Sharkfin and Hive MCP bridge binaries directly from their GHCR container images during `docker build`. Override either source image if needed:

```sh
SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.32.0 \
HIVE_IMAGE=ghcr.io/work-fort/hive:v0.10.1 \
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
