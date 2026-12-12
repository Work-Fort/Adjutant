# Adjutant

Container images for WorkFort agents.

An *adjutant* is whatever is running inside an agent VM: the thing that holds the identity token, reads its role from Hive, and acts on Sharkfin messages. This repo ships one or more runtime **variants** — each a self-contained image build under its own folder — so the contract (token in, Hive-driven behavior out) can stay the same while the local implementation evolves.

## Variants

| Folder | Image | Status | Notes |
|---|---|---|---|
| [`openai/`](openai/) | `ghcr.io/work-fort/adjutant-openai` | active | Static Go loop for OpenAI-compatible endpoints + Bash tools + KV-preserving self-compaction + `sharkfin watch`. |
| [`acp/`](acp/) | `ghcr.io/work-fort/adjutant-acp` | active | Minimal Go ACP supervisor for `agy acp` / stdio ACP agents + Bash tools + `pending-auth` gate. |
| [`claude-cli/`](claude-cli/) | `ghcr.io/work-fort/adjutant-claude-cli` | active | Debian slim + Sharkfin/Hive MCP bridges + responder loop; expects `claude` via shared `$ADJUTANT_TOOLS_DIR` mount or `ADJUTANT_RUNTIME_INSTALL_CLAUDE=1`. |
| [`tools-updater/`](tools-updater/) | `ghcr.io/work-fort/adjutant-tools-updater` | active | Proprietary-free helper that installs/updates external agent CLIs (`claude`, `agy`) into a shared `/opt/workfort/tools` volume. |

Each variant has its own `README.md` with image-specific details. The core runtime contract is shared — see below.

## Runtime contract

All variants prefer **TLS 1.3 mTLS** (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA` or per-service `SHARKFIN_*` / `HIVE_*` / `ADJUTANT_OPENAI_TLS_*`) with **mode-`0600` scoped key/file fallback** and **zero secrets in `argv`**. See [docs/deployment.md](docs/deployment.md) and each variant's `README.md` for full configuration details.

| Variable | Scope | Purpose |
|---|---|---|
| `ADJUTANT_TLS_CERT` / `_KEY` / `_CA` | shared | Fallback TLS 1.3 mTLS client cert, key, and CA PEM paths |
| `SHARKFIN_DAEMON`, `SHARKFIN_CLIENT_*`, `SHARKFIN_CREDENTIALS_FILE` | shared | Sharkfin daemon endpoint and mTLS or `0600` key auth |
| `HIVE_URL`, `HIVE_CLIENT_*`, `HIVE_TOKEN_FILE` | shared | Optional (`openai`/`acp`) or required (`claude-cli`) Hive auth |
| `ADJUTANT_GIT_REPO`, `ADJUTANT_GIT_SSH_KEY_FILE`, `ADJUTANT_GIT_TOKEN_FILE` | `openai` / `acp` | Non-interactive Git sync (`GIT_TERMINAL_PROMPT=0`) |
| `ADJUTANT_TOOLS_DIR` | shared | Shared external tools mount (`/opt/workfort/tools`; `/opt/workfort/tools/bin` on `PATH`) |

## Building

Each variant has its own mise task under `.mise/tasks/<variant>/`:

```sh
mise run claude-cli:build      # build the image locally
mise run claude-cli:import     # import into Nexus's containerd namespace
mise run tools-updater:test    # run tools-updater offline tests
mise run tools-updater:build   # build adjutant-tools-updater:local
```

Runtime variants pull the Sharkfin and Hive binaries directly from their GHCR release images during `docker build`. Override either source image if needed:

```sh
SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.33.0 \
HIVE_IMAGE=ghcr.io/work-fort/hive:v0.10.1 \
mise run claude-cli:build
```

## Running on Nexus

Container/VM name is the operator-visible label; the agent's in-chat name comes from Hive (`/v1/agents/me`). Mount mTLS certificates (or `0600` key files), writable `/state`, and shared tools (`/opt/workfort/tools:ro`, populated by `adjutant-tools-updater`):

```sh
nexus container create agent-1 \
  --image ghcr.io/work-fort/adjutant-claude-cli:v0.5.0 \
  --volume /srv/workfort-tools:/opt/workfort/tools:ro \
  --volume /srv/agents/agent-1/state:/state:rw \
  --volume /srv/agents/agent-1/creds.json:/root/.claude/.credentials.json:ro \
  --env HIVE_URL=https://hive.example:17443 \
  --env SHARKFIN_DAEMON=https://comms.example:443 \
  --env ADJUTANT_TLS_CERT=/certs/client.pem \
  --env ADJUTANT_TLS_KEY=/certs/client.key \
  --env ADJUTANT_TLS_CA=/certs/ca.pem
```

See [docs/deployment.md](docs/deployment.md) for per-variant mounts, auth options, and `adjutant-tools-updater` configuration.
