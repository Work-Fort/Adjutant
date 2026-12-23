# Adjutant

Container images for WorkFort agents.

An *adjutant* is whatever is running inside an agent VM: the thing that holds the identity token, reads its role from Hive, and acts on Sharkfin messages. This repo ships one or more runtime **variants** — each a self-contained image build under its own folder — so the contract (token in, Hive-driven behavior out) can stay the same while the local implementation evolves.

## Variants

| Folder | Image | Status | Notes |
|---|---|---|---|
| [`native/`](native/) | `ghcr.io/work-fort/adjutant-native` (deprecated alias `ghcr.io/work-fort/adjutant-openai`) | active | Static Go loop for OpenAI-compatible, Google Gemini, Anthropic Messages and ChatGPT/Responses endpoints + Bash tools + KV-preserving self-compaction + `sharkfin watch`. |
| [`acp/`](acp/) | `ghcr.io/work-fort/adjutant-acp` | active | Minimal Go ACP supervisor for `agy acp`, `claude-agent-acp`, and generic stdio ACP agents + Bash tools + `pending-auth` gate. |
| [`tools-updater/`](tools-updater/) | `ghcr.io/work-fort/adjutant-tools-updater` | active | Proprietary-free helper that installs/updates external agent CLIs (`claude`, `agy`, `claude-agent-acp`) into a shared `/opt/workfort/tools` volume. |

Each variant has its own `README.md` with image-specific details. The core runtime contract is shared — see below.

These images are generic. Tools that only one agent needs go into a local image built from a release; see [Agents that need extra tools](docs/deployment.md#agents-that-need-extra-tools).

## Runtime contract

All variants prefer **TLS 1.3 mTLS** (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA` or per-service `SHARKFIN_*` / `HIVE_*` / `ADJUTANT_OPENAI_TLS_*`) with **mode-`0600` scoped key/file fallback** and **zero secrets in `argv`**. See [docs/deployment.md](docs/deployment.md) and each variant's `README.md` for full configuration details.

| Variable | Scope | Purpose |
|---|---|---|
| `ADJUTANT_TLS_CERT` / `_KEY` / `_CA` | shared | Fallback TLS 1.3 mTLS client cert, key, and CA PEM paths |
| `SHARKFIN_DAEMON`, `SHARKFIN_CLIENT_*`, `SHARKFIN_CREDENTIALS_FILE` | shared | Sharkfin daemon endpoint and mTLS or `0600` key auth |
| `HIVE_URL`, `HIVE_CLIENT_*`, `HIVE_TOKEN_FILE` | shared | Optional Hive provisioning (`/v1/agents/me/provisioning` with `/v1/agents/me` `403`/`404` fallback, 10×2s boot retry) |
| `ADJUTANT_HIVE_MEMORY_MAX_BYTES` | `native` / `acp` | Max inline bytes of Hive agent memory hydrated before overflowing to a `hive memory get <id>` index (default `16384`) |
| `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES` | `native` / `acp` | Same, for the memory documents shared by the agent's Hive team; a separate budget (default `8192`) |
| `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` | `native` / `acp` | Same, for Hive organization memory shared by every agent; a separate budget (default `8192`) |
| `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES` | `native` / `acp` | Same, for Hive project memory shared by the agent's project; a separate budget (default `8192`) |
| `ADJUTANT_GIT_REPO`, `ADJUTANT_GIT_SSH_KEY_FILE`, `ADJUTANT_GIT_TOKEN_FILE` | `native` / `acp` | Non-interactive Git sync (`GIT_TERMINAL_PROMPT=0`) |
| `ADJUTANT_PROXY_FILE`, `ADJUTANT_EXTRA_CA_FILE` | shared | Proxy and additional certificates of a company network. See [Company proxy and extra certificates](docs/deployment.md#company-proxy-and-extra-certificates) |
| `ADJUTANT_TOOLS_DIR` | shared | Shared external tools mount (`/opt/workfort/tools`; `/opt/workfort/tools/bin` on `PATH`) |

### Provider test

`--check` on both runtimes (or `adjutant check`) tests the configured provider with one tiny request and exits. It prints one JSON line, and the exit code gives the result: `0` ok, `1` failed, `2` invalid configuration, `77` sign-in rejected, `78` model not found, `79` unreachable, `80` limit reached, `81` tool missing, `82` timeout. See [`native/README.md`](native/README.md#provider-test---check) and [`acp/README.md`](acp/README.md#provider-test---check).

### Reminders and version

Both runtimes have `adjutant cron` for reminders the agent sets for itself, repeating (`--every`, `--schedule`) or one-time (`--in`, `--at`), and `adjutant version` (or `--version`), which prints the runner's release. See [`native/README.md`](native/README.md#reminders-adjutant-cron) and [`acp/README.md`](acp/README.md#reminders-adjutant-cron).

### Web search

Both runtimes have `websearch` (also `adjutant websearch`), the standard web search tool for agents: one JSON result format for every provider, Brave (`bx`, bundled and pinned) first. The key is a read-only JSON file, never an environment variable. See [`acp/README.md`](acp/README.md#web-search-websearch) and `adjutant skills show adjutant-web-search`.

## Sharkfin card presses (ACP and native)

A press appears in the sender header, before the original message text. For example:

```text
[#design#13] kazw (user) pressed "approve" on card #design#12 (revision 2; action 17; button text written by the card's agent; read input: sharkfin card action 17): @design-lead [card #design#12, action 17] Approve
```

Only Sharkfin's `metadata.a2ui_card_action` creates that header. `fixed` means the card's agent wrote the button text; `bound` means the text came from the form. Missing, malformed or unknown actions appear as ordinary messages, even if the body looks like a press. The same rule applies to queued messages and native restart context. Sharkfin v0.117.0 includes the metadata only in history. From v0.117.1 on, live and replayed watch notifications carry it in `Notification.metadata.a2ui_card_action`. The tests use frames captured from Sharkfin v0.133.0's own notification handler. Both images bundle the v0.132.1 CLI with `card action`. Older servers without action metadata still deliver ordinary messages.

To verify a press and read its form input, run `sharkfin card action 17` (use the action ID). Match `actor` to the sender and `reply_seq` to the reply number (13 here). Match `channel`, `seq` and `name` to the card and button you sent (`design`, 12, `approve`). **Do not act on a mismatch or “not found”.** Anyone can type a real action ID.

A press keeps the priority of the person's mention: ACP can interrupt under its usual grace rules, native steers between tool steps, and one-shot workers still receive messages after their turn. A press by itself does not add urgency.

## Building

Each variant has its own mise task under `.mise/tasks/<variant>/`:

```sh
mise run native:test           # run native unit tests
mise run native:build          # build adjutant-native:local
mise run acp:test              # run acp unit tests
mise run acp:build             # build adjutant-acp:local
mise run check:bundled-tools   # check that all images bundle the same Sharkfin, Hive, Combine, Flow and bx
mise run check:image -- adjutant-acp:local   # print the bundled versions and test the state folders of a built image
mise run check:no-vendor-tools -- adjutant-acp:local   # fail if any layer of a built image contains Claude Code, agy or Copilot
mise run tools-updater:test    # run tools-updater offline tests
mise run tools-updater:build   # build adjutant-tools-updater:local
```

`mise.toml` pins the Go toolchain (`mise install` fetches it). On hosts with less than 3 GiB of RAM, the Go test tasks
(`native:test`, `acp:test`, `native:smoke-gemini`, `native:smoke-responses`, `native:smoke-anthropic`) set `GOFLAGS=-p=1 GOGC=25` automatically, because linking
`anthropic-sdk-go` with default parallelism can run a 2 GB VM out of memory. Existing `GOFLAGS`/`GOGC` values win;
`ADJUTANT_LOW_RAM=1` forces the low-RAM settings and `ADJUTANT_LOW_RAM=0` turns them off.

Runtime variants pull the Sharkfin, Hive, Combine, and Flow binaries directly from their GHCR release images during `docker build` on top of `registry.fedoraproject.org/fedora-minimal:45`. The versions are the `ARG` lines at the top of `acp/Dockerfile` and `openai/Dockerfile`; change them in both together (CI fails if they differ). Override any source image if needed:

```sh
SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.132.1 \
HIVE_IMAGE=ghcr.io/work-fort/hive:v0.74.0 \
COMBINE_IMAGE=ghcr.io/work-fort/combine:v0.31.2 \
FLOW_IMAGE=ghcr.io/work-fort/flow:v0.98.2 \
mise run acp:build
```

## Running on Nexus

Container/VM name is the operator-visible label; the agent's in-chat name comes from Hive (`/v1/agents/me`) or `ADJUTANT_AGENT_NAME`. Mount mTLS certificates (or `0600` key files), writable `/state`, and shared tools (`/opt/workfort/tools:ro`, populated by `adjutant-tools-updater`):

```sh
nexus vm create agent-1 \
  --image ghcr.io/work-fort/adjutant-acp:v0.5.2 \
  --share workfort-tools \
  --drive agent-1-state:/state \
  --env ADJUTANT_AGENT_NAME=agent-1 \
  --env SHARKFIN_DAEMON=https://comms.example:443 \
  --env SHARKFIN_TOKEN_FILE=/run/secrets/sharkfin-token
```

See [docs/deployment.md](docs/deployment.md) for per-variant mounts, auth options, and `adjutant-tools-updater` configuration.
