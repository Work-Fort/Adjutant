# Deployment & Secret Hygiene Guide

This guide defines the runtime authentication, secret-handling, and container mount patterns across all active Adjutant variants (`native/`, `acp/`, and `tools-updater/`).

## Secret Hygiene Rules

1. **Never pass secrets in `argv`.** Command-line flags are visible via `/proc/<pid>/cmdline`, `ps`, and container inspect logs. Pass credentials via mounted `0600` files (preferred), environment variables, or MCP `env` blocks — never inside `args` arrays or URLs.
2. **Prefer TLS 1.3 mTLS (`step-ca` or internal CA).** Configure shared client certificate paths (`ADJUTANT_TLS_CERT`, `ADJUTANT_TLS_KEY`, `ADJUTANT_TLS_CA`) or per-service overrides (`SHARKFIN_CLIENT_*`, `HIVE_CLIENT_*`, `ADJUTANT_OPENAI_TLS_*`). All runtime images are based on `registry.fedoraproject.org/fedora-minimal:45` and ensure `/etc/ssl/certs/ca-certificates.crt` exists (symlinked to Fedora's CA bundle) for seamless `SSL_CERT_FILE`, `HIVE_CA_CERT`, and container CA bind-mounts.
3. **Use scoped key/file fallback when mTLS is unavailable.** Mount read-only `0600` secret files (`ADJUTANT_OPENAI_API_KEY_FILE`, `SHARKFIN_CREDENTIALS_FILE` / `SHARKFIN_TOKEN_FILE` / `.sharkfin/`, `HIVE_TOKEN_FILE`, `ADJUTANT_GIT_TOKEN_FILE`).
4. **Never bake credentials or proprietary binaries into public images.**
5. **Isolate untrusted model sandboxes.** Keep upstream LLM provider keys (and, where possible, comms credentials) outside untrusted/research sandboxes behind an authenticated proxy bound to a per-sandbox identity/token.

## Variant Summary

### 1. `native/` (`ghcr.io/work-fort/adjutant-native`)
- **Inbound ports:** None by default. `ADJUTANT_HEALTH_ADDR` opens one for the [liveness endpoint](#liveness-endpoint-livez).
- **Required env:** `ADJUTANT_NATIVE_BASE_URL`, `ADJUTANT_NATIVE_MODEL` (or the compat `ADJUTANT_OPENAI_BASE_URL`, `ADJUTANT_OPENAI_MODEL`; unless provided by `HIVE_URL`); optionally set `ADJUTANT_AGENT_NAME` when running standalone without Hive and `ADJUTANT_HIVE_MEMORY_MAX_BYTES` (default `16384`) and `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES`, `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` and `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES` (each default `8192`) to bound inline Hive agent, team, organization and project memory hydration. When `HIVE_URL` is set, `adjutant-native` fetches `/v1/agents/me/provisioning` (falling back to `/v1/agents/me` on HTTP `403`/`404`) and refreshes after context compaction without disturbing the compaction prefix cache.
- **Lifecycle & guardrails:** Runs under `catatonit` (`PID 1` zombie reaper), bundles `sharkfin:v0.214.0`, claims its Sharkfin role handle once at boot (`ADJUTANT_SHARKFIN_HANDLE` override) and keeps it across routine restarts (no release on `SIGTERM`; Sharkfin's handle listen grace covers the gap), blocks unbounded polling loops (`guard.CheckBashCommand`) before `bash` execution, kills child process groups on timeout, and injects urgent human `@mentions` directly into conversation history between tool steps without cancelling the active turn.
- **Ephemeral Flow workers:** `FLOW_WORK_ITEM_ID` alone (as set by Flow's `spawn_worker`) runs one work item and exits, as in `adjutant-acp` below, with any provider including keyless local models. Sharkfin and Hive are optional. Exit code `0` means handed in or `SIGTERM`, `77` a rejected API key, `2` a configuration error and `1` any other failure. See `native/README.md`.
- **Mounts:** the runner's state drive at `/var/lib/adjutant/state` (Sharkfin watch cursor; the image starts as root and the runner drops itself to `999`, see [Runtime Users](#runtime-users-adjutant-999-agent-1000)), migrated once from `/state` when that is still mounted, and `/workspace`; read-only `0600` key/cert files, readable by `1000` where tools use them (`ADJUTANT_GIT_TOKEN_FILE`: its `git-askpass.sh` is then in `/run/adjutant-tools`).
- **ChatGPT sign-ins:** Run one `adjutant-native --auth-keeper` VM or container per installation with `ADJUTANT_AUTH_KEEPER_SHARE_DIR` set (see [native/README.md](../native/README.md#chatgpt-plan-keeper---auth-keeper)). It serves every ChatGPT account whose `keeper` in Hive is its identity, including accounts added later. Give it a private, persistent state drive that nothing else mounts, and the share directory writable. Each agent mounts **only the folder of its own account**, read-only, at `/run/workfort-auth/<credential_ref>`, never the whole share, which holds the tokens of all accounts. Mount the folder, not the `access-token` file: the file is replaced atomically on every renewal, so a file mount would keep showing the old token. Set `ADJUTANT_AUTH_KEEPER_OUTPUT_MODE` (such as `0640`) if agents run as another user. When switching from `ADJUTANT_AUTH_KEEPER_ACCOUNT`, keep the state drive: the existing sign-in is taken over. Started as root, `adjutant-native --auth-keeper` also drops to UID 999:999 like the runner, so mount its state drive at `/var/lib/adjutant/state` and make `ADJUTANT_AUTH_KEEPER_SHARE_DIR` writable by UID 999.
- **Gemini API fallback:** `ADJUTANT_PROVIDER=google` with a `0600` key file (`ADJUTANT_OPENAI_API_KEY_FILE`) runs on Google AI Studio's OpenAI-compatible endpoint; see [gemini-api-mode.md](gemini-api-mode.md).
- **Hosted OpenAI-compatible providers (Novita / Kimi K2):** see [openai-compatible-providers.md](openai-compatible-providers.md), including `ADJUTANT_OPENAI_ECHO_REASONING_CONTENT`.
- **Git:** `GIT_TERMINAL_PROMPT=0` and `GIT_CONFIG_NOSYSTEM=1` are baked in; set `ADJUTANT_GIT_REPO` plus mounted `ADJUTANT_GIT_SSH_KEY_FILE` or `ADJUTANT_GIT_TOKEN_FILE`.

### 2. `acp/` (`ghcr.io/work-fort/adjutant-acp`)
- **Inbound ports:** None by default. `ADJUTANT_HEALTH_ADDR` opens one for the [liveness endpoint](#liveness-endpoint-livez).
- **Binary mount & presets:** Proprietary CLIs are not baked in; mount shared tools read-only at `/opt/workfort/tools:ro` (`$ADJUTANT_TOOLS_DIR/bin/agy` or `$ADJUTANT_TOOLS_DIR/bin/claude-agent-acp` checked automatically based on `ADJUTANT_ACP_MODE`) or set `ADJUTANT_ACP_BIN`. Set `ADJUTANT_AGENT_NAME` when running without Hive. When `HIVE_URL` is set, `adjutant-acp` fetches `/v1/agents/me/provisioning` (falling back to `/v1/agents/me` on HTTP `403`/`404`, bounded by `ADJUTANT_HIVE_MEMORY_MAX_BYTES`, `ADJUTANT_HIVE_TEAM_MEMORY_MAX_BYTES`, `ADJUTANT_HIVE_ORG_MEMORY_MAX_BYTES` and `ADJUTANT_HIVE_PROJECT_MEMORY_MAX_BYTES`) and refreshes on fresh ACP session restarts.
- **Lifecycle & guardrails:** Runs under `catatonit` (`PID 1` zombie reaper), bundles `sharkfin:v0.214.0`, claims its Sharkfin role handle fail-open at boot and keeps it across routine restarts, merges `BASH_DEFAULT_TIMEOUT_MS` (`120000`), `BASH_MAX_TIMEOUT_MS` (`300000`), and the `adjutant-acp --guard-bash` `PreToolUse` hook into `$CLAUDE_CONFIG_DIR/settings.json` (plus `session/request_permission` command filtering), sends `session/cancel` when ACP stdout stays idle past `ADJUTANT_IDLE_TURN_TIMEOUT` (`5m`), kills subprocess groups on `Close()`, and keeps `sharkfin watch` running concurrently so direct human `@mentions` after `ADJUTANT_PREEMPT_GRACE` (`15s`) trigger a medium redirect (`session/cancel` that keeps the live `sessionId` open when the ACP server settles cleanly within grace, resetting the session only on cancel timeout or subprocess exit).
- **Ephemeral Flow workers:** When `FLOW_WORK_ITEM_ID` (or `--work-item`) is set (Flow `v0.13.0` `spawn_worker` sets it together with `FLOW_INSTANCE_ID` and `ADJUTANT_SHARKFIN_HANDLE=""`), the runner uses Sharkfin to report `working` with the work item and to give the agent the [mentions and direct messages](#sharkfin-in-a-flow-worker) of its Sharkfin identity, fetches the work item via the bundled `flow` CLI (inheriting `FLOW_*` mTLS/token file env), prompts the agent until the item has left In Progress (at most 5 reminders, all turns together capped by `ADJUTANT_WORKER_TIMEOUT` (`2h`; `0`: unlimited), with a warning at 80 % and a last turn of `ADJUTANT_WORKER_WRAPUP` (`5m`) to save the work, see [Time Limit of a Flow Worker](#time-limit-of-a-flow-worker)), runs the `prompt_done` hook after every turn, and exits `0` once the item is handed in or on `SIGTERM` teardown, `77` if the provider rejected the sign-in or API key (with a mounted credential file only after waiting up to `ADJUTANT_WORKER_AUTH_RETRY_WAIT`, `30s`, for a rotated one and retrying once) or the sign-in file is still missing after 30 seconds, and `1` on other failures. See `acp/README.md`.
- **State mount:** One private, writable `/state` drive per instance (`--gemini-dir /state/gemini` for `agy`; `CLAUDE_CONFIG_DIR=/state/claude` for `claude-agent-acp` unless `ANTHROPIC_API_KEY_FILE` is set) so per-VM sessions, locks, and transcripts stay isolated. For single-operator shared-auth clusters, run one dedicated `adjutant-acp --auth-keeper` VM holding private `/state/claude` refresh tokens that refreshes proactively by invoking the unmodified `claude` CLI and publishes `refreshToken`-stripped worker JSON files atomically into a shared `:rw` mount (`ADJUTANT_AUTH_KEEPER_CLAUDE_OUT`). Worker VMs mount that share `:ro` with `ADJUTANT_CLAUDE_CREDENTIALS_FILE` (or `ADJUTANT_GEMINI_TOKEN_FILE` for generic atomic `0600` sync), waiting in `pending-auth`, atomically copying (`0600` temp + `rename`) into private `/state/...`, restarting the ACP session whenever rotated tokens arrive, and re-syncing/retrying once on expiry-boundary errors. Never allow concurrent writers to race on OAuth token refreshes.
- **Headless keyring bypass:** `DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent` is set unconditionally so `agy` writes file-backed tokens (`0600`). To authenticate interactively via container/VM PTY:
  ```sh
  DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent /opt/workfort/tools/bin/agy acp --login --gemini-dir /state/gemini
  ```

### 3. `tools-updater/` (`ghcr.io/work-fort/adjutant-tools-updater`)
- **Role:** Runs as a one-shot (`UPDATE_INTERVAL=0`) or periodic container writing external CLIs (`claude`, `agy`, `claude-agent-acp`) into a shared tools volume (`ADJUTANT_TOOLS_DIR=/opt/workfort/tools`) with `umask 0022` and `0755`/`0644` permissions suitable for NFSv4.2 `root_squash` read-only cluster mounts (`:ro`).
- **First install:** an empty volume is enough. `claude`, `agy` and `claude-agent-acp` come straight from their vendors; pick tools with `TOOLS_ENABLED`.
- **Results:** `tools-updater-result.json` in the volume has the state, version and failure reason per tool, also during the run. See [tools-updater/README.md](../tools-updater/README.md#result-file).

## Flow Templates Other Than the Dual-Forge SDLC

Workers of both variants follow the dual-forge SDLC template (`stp_df_in_progress`, `trn_df_review`, a pushed branch) unless the runtime config of the Flow instance sets these variables. Unset means unchanged, and persistent runners ignore them.

| Variable | Default | Meaning |
|---|---|---|
| `FLOW_WORKING_STEP` | `stp_df_in_progress` | Step in which the worker works |
| `FLOW_HAND_IN_TRANSITION` | `trn_df_review` | Transition that hands the item in; required with `FLOW_WORKER_OUTPUT=none` |
| `FLOW_WORKER_OUTPUT` | `git` | `git`, or `none` for items without a git repository |

For example, for a template without git (leave `ADJUTANT_GIT_REPO` unset, too):

```sh
FLOW_WORKING_STEP=stp_tw_in_progress
FLOW_HAND_IN_TRANSITION=trn_tw_hand_in
FLOW_WORKER_OUTPUT=none
```

The item's description or the agent's role instructions must then say how the result is delivered: the runner saves nothing from the VM, also not at the time limit. Invalid values end the worker with exit code `2` before its first turn. See "Other Flow templates" in `acp/README.md` and `native/README.md`.

## Tool VM of a Flow Worker

`adjutant-native` workers can run their tools in a VM of their own, which has no credentials: set `ADJUTANT_TOOL_BACKEND=nexus-exec`, or let Flow set `FLOW_TOOL_VM=1`. The default is `local`. `adjutant-acp` does not support it.

| Variable | Needed | Meaning |
|---|---|---|
| `ADJUTANT_TOOL_BACKEND` | one of these two | `nexus-exec` or `local` |
| `FLOW_TOOL_VM` | one of these two | `1` is the same as `nexus-exec` |
| `FLOW_WORK_ITEM_ID`, `FLOW_SPAWN_ATTEMPT_ID`, `FLOW_URL` | yes | Set by Flow; the runner asks Flow for the tool VM of this attempt |
| `NEXUS_CA_CERT` | with a private CA | CA of the Nexus node; `ADJUTANT_TLS_CA` if unset |

- **Runner VM:** keeps the git credentials, client certificates and provider keys. It must reach Flow, the git remote and the Nexus node of the tool VM.
- **Tool VM:** its image needs `bash`, `git` and the project's toolchain, and a `/workspace` that the exec user can write. Do not mount any secret or shared credential drive there.
- **Nexus limits:** the exec limits for stdin and output must be larger than the repository's git bundle and the bundle of the changes. The runner takes at most 256 MiB back.
- **Invalid configuration** ends the worker with exit code `2`. It never falls back to local tools.

See [native/README.md](../native/README.md#tool-vm-nexus-exec).

## Time Limit of a Flow Worker

Both variants handle `ADJUTANT_WORKER_TIMEOUT` (`2h`) the same way. `0`, `unlimited` or `none` means unlimited: no hard cap, no warning and no deadline in the prompt, unless the work item sets `time_budget`. A negative value, or one that is not a duration, is ignored with a warning, and the default applies. A work item's `time_budget` field lowers the limit (to at least 5 minutes; `due_at` does not), and the first prompt and the warning say "Finish by <time>". Persistent agents can have a turn budget (`ADJUTANT_TURN_BUDGET` or Hive `settings.turn_budget`, off by default), with a warning at 80 % and a last turn of `ADJUTANT_TURN_WRAPUP` (`3m`), and can go to sleep when idle (`ADJUTANT_SLEEP_AFTER` or Hive `settings.sleep_after`, off by default; only with `FLOW_URL` and a Hive wake spec): after the idle time they drain with a handoff note and exit `75`, so that the VM stops with `restart_policy: none` until Flow wakes it. At 80 % the agent is warned once to commit and push. At the limit it gets one last turn of at most `ADJUTANT_WORKER_WRAPUP` (`5m`, on top of the limit, so plan for 2 hours 5 minutes plus a minute for git) to push and say what is left, without handing in. Then the runner itself commits what is left (`git add -A`, respecting `.gitignore`) and pushes it to `wip/<item>` on the remote of the item's branch, never to the item's branch or `master` and never with force, and not at all if the record's secret filter matches the changes. The record says `wip pushed: ...` or `wip not pushed: <reason>`. The exit code stays `1`.

- **Git credentials:** the runner pushes with its own environment, so the workspace's remote must accept pushes of new `wip/*` branches from the worker.
- **Off switch:** `ADJUTANT_WORKER_WRAPUP=0` turns off the last turn and the runner's push; the warning stays.

See [acp/README.md](../acp/README.md#time-limit-warning-last-turn-and-saved-work).

## Sharkfin in a Flow Worker

Workers of both variants are reachable on Sharkfin while they run. The runner follows the identity the worker's `sharkfin` CLI uses (`SHARKFIN_IDENTITY`, `.sharkfin/config.yaml` in the workspace or above it, the first label of the CN of `SHARKFIN_CLIENT_CERT`, then the user's `sharkfin/config.yaml`), with a cursor of its own that starts with the worker, and gives the agent direct messages and `@<identity>` mentions after each turn, when it hands the item in (the hand-in is held, at most 3 times, until it answered them), and in turns of their own before it exits. Messages that name only other work items (`wi_…`) reach it too, marked as such, and the agent judges whether they are for it. See [acp/README.md](../acp/README.md#sharkfin-mentions-and-direct-messages).

- **Environment:** nothing new. The worker needs what its `sharkfin` CLI already uses to send; `ADJUTANT_SHARKFIN_HANDLE` stays `""` for workers and is not used.
- **Policy:** the identity must be allowed to read the channels it should be reached in, as for `sharkfin watch`. A refusal (`403`) only stops the following; the work item goes on.

## Record of a Flow Worker

Flow workers of both variants print a short record of the agent's work to their log: git pushes and failed commands as they happen, and the agent's final message at the end. `grep 'record: '` finds it. It is at most 12 KiB, and on `SIGTERM` it is printed at once, so a short stop time is enough. See [acp/README.md](../acp/README.md#record-of-the-work).

- **Who can read it:** everybody who can read the worker's log. Flow keeps the end of the log for some days after the item closes.
- **Secrets:** known values and known formats are removed, and command output is not printed. **Remaining risk:** a secret in an unknown format that the agent writes in its own message or in the first line of a failed command cannot always be recognised.
- **Off switch:** `ADJUTANT_WORKER_RECORD=0`. Agent logs and provider errors in the worker's log are filtered in any case, and `adjutant-native` workers do not print the agent's last answer to stdout.
- **Final message:** a Flow version that reads the log before it asks the worker to stop usually misses the end part. The pushes and failed commands from before the hand-in are in the log anyway.

## Claude Code Settings Overlay

`adjutant-acp` in a Claude ACP mode can seed Claude Code settings on every start, also on fresh ephemeral `/state` drives, without org policy in this repository. Example: no attribution lines in commits and pull requests.

```sh
ADJUTANT_CLAUDE_SETTINGS_JSON='{"attribution":{"commit":"","pr":""}}'
# or
ADJUTANT_CLAUDE_SETTINGS_JSON_FILE=/etc/adjutant/claude-settings.json
```

- **Variables:** `ADJUTANT_CLAUDE_SETTINGS_JSON` holds a JSON object; `ADJUTANT_CLAUDE_SETTINGS_JSON_FILE` names a file with one. If both are set, the inline value is used.
- **Merge:** the object is deep-merged into `$CLAUDE_CONFIG_DIR/settings.json`: nested objects merge key by key, scalars and arrays of the overlay replace the existing value, and keys the overlay does not set (`model`, …) stay. The file is only rewritten when it changes, so restarts do not touch it.
- **Adjutant's settings:** `env.BASH_DEFAULT_TIMEOUT_MS` and `env.BASH_MAX_TIMEOUT_MS` come from the overlay if it sets them, otherwise from `ADJUTANT_BASH_*_TIMEOUT_MS`. The `adjutant-acp --guard-bash` `PreToolUse` hook is always added back after the merge, so an overlay cannot remove it.
- **Fail-open:** invalid JSON, a value that is not an object, or an unreadable file is logged (`claude settings overlay ignored: ...`) and skipped; the agent starts without the overlay.
- **Secrets:** do not put credentials in the overlay; use the secret mounts instead.

## Company Proxy and Extra Certificates

Two files make `adjutant-native`, `adjutant-acp` and `tools-updater` work in a network with a proxy, or with one that inspects TLS traffic. The variables hold paths, because a proxy URL can contain a password. Flow sets both for its workers.

| Variable | File |
|---|---|
| `ADJUTANT_PROXY_FILE` | `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`, one `NAME=value` per line. Values are taken literally: no quotes, no shell. At least one proxy is required, as an `http://` or `https://` URL with URL-encoded user name and password |
| `ADJUTANT_EXTRA_CA_FILE` | PEM certificates to trust **in addition to** the normal ones, and nothing else |

```
HTTPS_PROXY=http://user:p%40ssword@proxy.example:3128
NO_PROXY=intranet.example
```

- **Bad files stop the container:** if a variable is set and its file is missing, unreadable or not valid, the exit code is `2` and the log says why, without the values. It never continues without the settings. The files must be readable by user `1000` and are read once, at the start. `--check` uses them too, with a temporary bundle: it prints `failed` and exits with `2` for a bad file, and reports a proxy that does not work as `unreachable` (`79`).
- **Proxy:** the file replaces all proxy variables of the container, in upper and lower case, for the runner and every program it starts. Without the file, standard proxy variables set on the container still work.
- **Never through the proxy:** loopback, `host.docker.internal`, `host.containers.internal` and the hosts of `HIVE_URL`, `FLOW_URL`, `COMBINE_URL`, `COMBINE_SERVER_URL`, `SHARKFIN_DAEMON`, `SHARKFIN_URL`, `NEXUS_URL`, `STARPORT_URL` and `STARPORT_PYLON_URL`. They are added to `NO_PROXY`. Add any other internal host yourself, for example a model server in your network or a Sharkfin server that is only in `.sharkfin/config.yaml`.
- **Certificates:** the runner writes the normal and the extra ones to `$ADJUTANT_STATE_DIR/network/ca-bundle.pem` and points OpenSSL, Go, curl, Python and git to it. Node.js programs and Claude Code get the extra file in `NODE_EXTRA_CA_CERTS`. CA files that were already set in `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`, `GIT_SSL_CAINFO` or `NODE_EXTRA_CA_CERTS` stay trusted.
- **WorkFort services keep their own CA settings** (`HIVE_CA_CERT` and so on). For git, a `GIT_SSL_CAINFO` from before stays the only CA for their hosts.
- **TLS 1.2** is accepted from LLM providers, because some inspecting proxies do not speak 1.3. Hive still needs 1.3.
- **Logs:** the proxy's address and password are replaced by `[proxy]`, also in the output of the agent program. Without a password, the user name is replaced too, because it can be an access token. The agent itself can read the password, because its commands use the proxy.
- **Not supported:** proxies that are chosen by a script (PAC) or need a Windows sign-in.

## Liveness Endpoint (`/livez`)

Set `ADJUTANT_HEALTH_ADDR=:17990` on persistent agents to let Nexus check them from the host, over the VM's network address:

```sh
curl -i http://<vm-address>:17990/livez
```

- **`503`:** a restart of the VM could help. The body is `start_failed` (the agent has not started for 5 minutes) or `stuck` (the runner's main loop makes no progress).
- **`200`:** everything else. A restart does not fix a missing sign-in, a provider limit or failing prompts, and it would reset the failure count. Use `adjutant drain --status --json` to see those.
- **Check settings:** allow a few seconds per request and require several failures in a row, because a busy VM can answer late. A refused connection is normal while the VM boots.
- **Network:** plain HTTP without authentication. Keep the port inside the VM network.
- **Default:** off. Ephemeral Flow workers never serve it, even if the variable is set.

See [acp/README.md](../acp/README.md#liveness-endpoint-livez) and [native/README.md](../native/README.md#liveness-endpoint-livez) for the exact rules.

## Lent Phones (`adb`)

Both images ship `adb` (Fedora `android-tools`). Nexus can lend a phone to a VM at any time, also while the VM runs, and take it back. The runner follows this by itself; the VM and the agent are not restarted.

**Snapshot file:** Nexus keeps the phones lent to the VM in `/run/nexus/remote-devices/endpoints.json` (Proto `workfort.nexus.v1.RemoteDeviceEndpointSnapshot`). The runner reads it at startup, every 2 seconds, and when a lease expires. It then:

- lists each lent phone in `adb devices`, connected or not;
- ends the connection of a phone that is no longer lent. It never disconnects an address that you connected yourself;
- sets `NEXUS_DEVICE_ADB` when exactly one phone is lent, and removes it otherwise;
- leaves `ANDROID_SERIAL` unset, and removes one that equals `NEXUS_DEVICE_ADB` at startup. `adb` finds a single lent phone without it, also after the phone comes back on another port. An `ANDROID_SERIAL` you set yourself is kept.

**Connections:** a phone can be lent to several VMs, but only one at a time can be connected. The runner therefore connects a phone when a command first uses it (`adb shell`, `adb install`), without any extra step for the agent:

- A persistent agent keeps the phone until its turn has ended and no background task runs. A command that still uses the phone then keeps it until it ends.
- An ephemeral Flow worker keeps the phone until the worker exits, also between its turns.

A missing or invalid snapshot means that no phone is lent. One bad `adb` entry makes the whole snapshot invalid; entries of other kinds and unknown fields are ignored, so a newer Nexus can add fields. `ADJUTANT_REMOTE_DEVICES_FILE` changes the path; the runner then gives tools the same path in `NEXUS_REMOTE_DEVICES_FILE`.

**VMs without the snapshot file:** the runner offers the phone in `NEXUS_DEVICE_ADB=<gateway>:<port>` in the same way. As soon as a snapshot file appears, only the snapshot counts.

**Key:** Nexus shares the agent's persistent ADB key pair read-only as `/run/workfort-adb/adbkey` and `/run/workfort-adb/adbkey.pub`, so a phone is approved only once per agent. It is the only key the runner's `adb` uses: the runner links it as the default key in a private `HOME` (`/var/lib/adjutant` with the UID split) and ignores `ADB_VENDOR_KEYS`, which tools do not get either. If one of the files is missing, empty or unreadable, the runner logs `deferring managed attach`, starts no `adb` server, and commands that need a phone fail until both can be read.

**Server:** tools reach a proxy of the runner on port 5037 of the VM's loopback address. It speaks the `adb` server protocol, lists the lent phones and connects one when a command needs it. The real `adb` server, which the runner starts with this key when a phone is first used, listens on another loopback port. The runner starts it again when a command needs a phone and that server is gone, was replaced, or loaded another key. If port 5037 is taken when the runner starts, it stops the `adb` server there and tries again until the port is free.

**Tools and the key:** with the UID split, tools (UID 1000) can use the server and the lent phones, but not read the key: the share must be `999:999` with mode `0500` for the folder and `0400` for both files. `TestRootADBKeyIsolation` (job suites `native-root` and `acp-root`) checks this with a synthetic key.

**Running processes:** a program gets the variables when it starts. `adjutant-native` starts each command with the current values. In `adjutant-acp` the coding agent keeps the values from its own start until its next restart, but the proxy is shared, so `adb devices` always shows the current phones, and `adb shell` reaches a single lent phone even if its port has changed.

A failed connect is not fatal. Leasing, the tunnel and authorization belong to Nexus, Scope and Hive.

## Lent Browsers (`scope-browser`)

Both images ship `scope-browser`, Scope's CLI for a browser tab that a user lends to the agent (Proto `workfort.scope.v1`). Nexus lists the lent browsers in the same snapshot file as the phones.

- **Found live:** every run of `scope-browser` reads the snapshot again: the file in `NEXUS_REMOTE_DEVICES_FILE`, else `/run/nexus/remote-devices/endpoints.json`. A browser that is lent, taken back or moved to another port while the agent runs needs no restart.
- **No variable:** the runner sets no `NEXUS_DEVICE_BROWSER` and removes one that it was started with. A running program would keep the old address, and `scope-browser` prefers the variable to the snapshot. To choose a browser, use `--endpoint`.
- **None or several:** without a lent browser the exit code is `3`. With several it is `2`, and the output lists the `lease_id` and `endpoint` of each.
- **Access:** the tool user (UID 1000) must be able to read the snapshot file.

## Rolling Updates (`adjutant drain`)

Replace persistent agents one at a time, starting with a canary, without cutting off a turn or losing messages. `adjutant drain` works the same in `adjutant-acp` and `adjutant-native`; see [acp/README.md](../acp/README.md#graceful-drain-adjutant-drain) for its behaviour.

**Before you start:** the runner state directory must be on an attached drive: `/var/lib/adjutant/state` for `adjutant-native`; for `adjutant-acp` either that or the `/state` drive (see [Runtime Users](#runtime-users-adjutant-999-agent-1000)). Unhandled messages, the Sharkfin cursor, the handoff attempt counter and, for `adjutant-acp`, the ID of the ACP session are saved there, and an image update discards the root filesystem.

For each VM:

1. Request the drain. It returns immediately.
   ```sh
   nexus vm exec <vm> -- adjutant drain
   ```
2. Check about once a minute until it prints `drained`. After its last turn the agent saves a handoff note, which can take a few minutes.
   ```sh
   nexus vm exec <vm> -- adjutant drain --status
   ```
   If it is not `drained` after 30 minutes, skip this VM and retry later. Do not force a stop.
   ```sh
   nexus vm exec <vm> -- adjutant drain --cancel
   ```
3. Once `drained`, stop the VM, update its image and start it. Do this within 15 minutes (`ADJUTANT_DRAIN_IDLE_TIMEOUT`), or the agent goes back to work. A drained runner exits well within the 10 seconds Nexus allows.
4. Wait until `adjutant drain --status --json` shows `"ready":true` and the agent is online in Sharkfin. `"state":"running"` alone is not enough: the runner answers before the agent has started. If it stays `false`, `unhealthy_reason` and `error` say why. An `adjutant-acp` agent whose program can load sessions [continues its conversation](../acp/README.md#resuming-the-session-after-a-restart); otherwise the agent resumes from its handoff note. Then it gets its saved messages. An `adjutant-native` agent also gets a [list of recent messages](../native/README.md#recent-messages-after-a-restart). Stop the rollout if this fails.

- **Handoff notes:** need a Hive with `/v1/agents/me/handoff`; update Hive first. The agent saves its note with `hive handoff`, so the `hive` CLI in the shared tools volume must have that command too. Without either, updates still work: see [acp/README.md](../acp/README.md#handoff-note) and [native/README.md](../native/README.md#handoff-note).
- **First update to a version with `drain`:** the old image does not have the command, so do that update while the agent is idle.
- **Emergency stop:** a plain stop (`SIGTERM`) still ends the runner immediately and cuts off the active turn. Messages waiting for a turn are saved.
- **Ephemeral Flow workers:** never drained; the command returns an error. They finish on the old image and new ones start on the new image.
- **Health alerting:** a monitor that polls `adjutant drain --status --json` (or consumes `agent.state_changed` with `reason=health_changed`) should know every `unhealthy_reason`: `starting`, `start_failed`, `sign_in`, `provider_limit`, `prompt_failed`, `watch_stalled` (the runner's Sharkfin watch loop has failed for 1 minute, or its state file cannot be saved, such as on a full `/state`) and `cron_failed` (schedules or Flow wakes do not reach the agent). The last two are runner conditions, reported only while the agent is otherwise healthy; see [acp/README.md](../acp/README.md#graceful-drain-adjutant-drain) and [native/README.md](../native/README.md#graceful-drain-adjutant-drain). There is no `/metrics` endpoint.
- **Before a rollout:** `adjutant drain --status --json` lists the running background tasks (`background_tasks`, `background_task_count`; a count of `0` means none, a missing count means the runner cannot tell). `drained` does not cover them and the replacement ends them: check first, and come back later if any run. `agent.state_changed` carries only `metadata.background_task_count`.

## Runtime Users (`adjutant` 999, `agent` 1000)

`adjutant-acp` and `adjutant-native` start as root (`USER 0`) and split into two users (design wi_b3fc4cb1 rev 2 with amendment 3). `adjutant-tools-updater` still runs as `USER 1000:1000`.

| User | UID:GID | HOME | Runs |
|---|---|---|---|
| `adjutant` | `999:999` | `/var/lib/adjutant` (`0700`, owner `999`) | the runner, once it drops privileges itself |
| `agent` | `1000:1000` | `/home/agent` | every tool, the ACP agent, git on the checkout |

- **Start:** `catatonit` is PID 1 as root. Nothing secret goes in its environment or arguments. In all three images (`adjutant-native`, `adjutant-acp` and the combined one) it starts the runner, or the combined image's supervisor, as root (wi_65ffa00d, wi_fb723ad1). The runner drops itself to `adjutant` (`999:999`) before it does any work and runs every tool, and under ACP the provider CLI, as `agent` (`1000:1000`, no supplementary groups, no capabilities, `no_new_privs`); see the READMEs of [`adjutant-native`](../native/README.md#privilege-drop-at-startup) and [`adjutant-acp`](../acp/README.md#privilege-drop-at-startup) for the steps. A start with `--user 1000:1000` still works and runs the runner unchanged, without the split.
- **Sign-in keeper of `adjutant-acp`:** `adjutant-acp --auth-keeper` (or `ADJUTANT_AUTH_KEEPER`) and `adjutant-acp models` started as root become `agent` (`1000:1000`) for good, with no groups, no capabilities and `no_new_privs`. They run no agent and no tools, only provider CLIs in private folders that the CLIs must be able to enter. Their state stays in `ADJUTANT_STATE_DIR` (`/state`), and the share keeps its owner. Processes of one user are not isolated from each other, so never run a keeper in a container or VM with a worker, and never give a worker the keeper's `/state`. `adjutant-native --auth-keeper` drops to `999:999` like its runner.
- **Provider folders (`adjutant-acp`):** the provider CLIs' config folders belong to `agent`, `0700`: `/state/claude`, `/state/gemini`, `/state/copilot` and `/state/grok`, or what `ADJUTANT_CLAUDE_CONFIG_DIR`, `ADJUTANT_GEMINI_DIR`, `ADJUTANT_COPILOT_CONFIG_DIR` and `ADJUTANT_GROK_CONFIG_DIR` name. They stay there when runner state moves to its own folder, so **an ACP agent needs `/state` on a drive** for sign-ins, conversations and their backup. Runner state is kept on the same drive unless `/var/lib/adjutant/state` is a drive of its own. The runner cannot open these folders or the shared sign-ins itself. It writes settings and guard hooks, copies sign-ins and checks them only through a helper that runs as `agent`. The shared sign-in files must therefore be readable by UID `1000`. Files that only the runner uses, such as mTLS keys, must be readable by UID `999`.
- **Runner state of `adjutant-acp` with one drive:** if no drive is mounted at `/var/lib/adjutant/state`, `adjutant-acp` keeps runner state in `/state/.adjutant-state` (`999:999`, `0700`), which it makes before the drop. `/state` must let UID `999` pass (`0755` or `0711`). Tools cannot read or change the content, but they own `/state` and can rename the folder; mount a drive at `/var/lib/adjutant/state` to rule that out. See [`adjutant-acp`](../acp/README.md#privilege-drop-at-startup).
- **Runner state:** otherwise, after the drop, runner state lives in `/var/lib/adjutant/state` (`999:999`, `0700`, under `/var/lib/adjutant` `0700`), out of reach of UID `1000`. Before the drop the runner creates it, or corrects the owner and mode of the directory itself (never its contents) when a volume is mounted there; a symlink there is refused. Old state in `ADJUTANT_STATE_DIR` (default `/state`) is migrated once: a helper running as UID `1000` reads it, and a file already in `/var/lib/adjutant/state` wins and is never overwritten. The runner then writes `.migrated` there and does not read the old state again; if state files but no `.migrated` are there, an earlier version migrated already and only `.migrated` is added. Flow mounts each local-mode agent's state volume at `/var/lib/adjutant/state` (Flow wi_669ae663); on Nexus, mount the runner's state drive there (`--drive <agent>-state:/var/lib/adjutant/state`). `/state` stays the tools' folder (provider sign-ins in `/state/claude`, `/state/gemini`, `/state/copilot`, owned `1000:1000`).
- **No way back to root:** the images contain no setuid or setgid files, no file capabilities, and no `sudo`, `su`, `newuidmap` or `newgidmap`. `agent` is in no group with `adjutant`, and nothing on the runner `PATH` (`/usr/local/bin:/usr/bin:/bin`), no runner binary, and no runner config (`/etc/adjutant`) or library directory is writable by `1000`. `mise run check:image <image>` checks all of this in CI, and `mise run check:image-privileges-test` tests the check (it must fail on a planted setuid binary).
- **Exec:** Nexus `Exec`, `ExecStream` and `ExecConsole` copy `spec.Process`, so a `nexus vm exec` into these images runs as root. Pass the user (`1000:1000`) when the command does tool work, so files in `/workspace` and `/state` keep their owner.
- **Worker VMs:** worker VM specs for these images must set `allow_root: true` with `allow_root_reason: "Adjutant runner drops to UID 999 and runs tools as UID 1000; wi_b3fc4cb1"`. Nexus supports the setting since wi_827a4af4, and Flow passes it for the workers it starts since wi_362ecf52.
- **Provider sign-ins under ACP:** in `adjutant-acp` the provider CLI and the tools it runs share UID `1000`. Operators should **assume** that every tool can read and reuse the provider sign-in (credential file or environment) in all four ACP login modes: a test with a fake provider CLI shows this, and real CLIs were not tested. Where a provider credential must be kept from tools, use `adjutant-native` only on a **pinned build that has passed the native canary**, including a token refresh and a runner restart. All images now start the runner as root, so the drop to UID `999` is on, also in the combined image, but that alone is not enough: under ACP the provider CLI itself runs as `1000`. See [`2026-12-30-acp-provider-credential-exposure.md`](2026-12-30-acp-provider-credential-exposure.md) (wi_bf42e928).
- **Sockets (wi_4d509eac):** the runner keeps `adjutant drain` on its private socket `/var/lib/adjutant/state/run/adjutant-drain.sock`, or `/state/.adjutant-state/run/adjutant-drain.sock` if `adjutant-acp` keeps its state there (`0600`, `999:999`, under `0700` directories), which UID `1000` cannot reach. Tools reach `adjutant bg` (native) and `adjutant cron` over a separate tool-only socket, `/run/adjutant-tools/tools.sock`: before the drop the runner creates `/run/adjutant-tools` as `999:1000` with mode `02750` (setgid, so the socket inherits group `1000` without `CAP_CHOWN`), and after the drop it verifies the directory is still `999:1000` `02750`, binds the socket `0660` and verifies its type, mode and owner (`999:1000`) before it accepts connections; an explicit `ADJUTANT_TOOLS_SOCKET` in a split-UID run gets the same directory and owner checks. In a split-UID run the path must be absolute and every ancestor directory up to `/` must be a real directory (no symlinks) owned by root or the runner and not group- or world-writable, except a root-owned sticky directory such as `/tmp`. An existing entry at the socket path is replaced only if it is a socket with mode `0660` and the expected owner and a connection to it is refused (`ECONNREFUSED`); a live socket, a wrong mode or owner, or any other dial error leaves it untouched and the runner refuses to start. Job notices and `bg` answers name `adjutant bg logs <id>`, never a log path; notices read the log through the same safe opener as `bg logs` (path derived from the job ID, no symlinks, regular files only), and filesystem errors reach tools without runner paths (the full cause goes to the runner log). The tool socket checks the peer with `SO_PEERCRED` before it reads a byte (only UID `1000`; in a single-UID run only the runner's own UID), bounds requests to 512 KiB and 5 s, and answers only `cron` and `bg`; `drain`, `status`, `hold`, `release` and every other action are refused. `adjutant bg logs` is served by the runner as a bounded tail, and no `bg` answer carries a runner path. The runner exports the socket path to tools as `ADJUTANT_TOOLS_SOCKET`; clients dial only that socket and never retry through the drain socket. The canaries (`adjutant-canary`, `toolsock/*` checks) prove this in a real split-UID run.
- **Other files for tools:** after the drop, the runner also puts these in `/run/adjutant-tools`, where tools can read but not change them: the git askpass helper (`0750`), the Sharkfin sender metadata and the hand-in report (`0640`), the certificate bundles made from `ADJUTANT_EXTRA_CA_FILE` (`0640`) and, in `adjutant-acp`, the socket that the Bash guard hook asks before a hand-in (`handin.sock`, `0660`, only UID `1000` is answered). The peer check tells that a tool asks, not that it is the hook: the guard hooks are advisory, since a tool can edit them.
- **Out of scope for v1:** VMs with `nested_containers`. That launch policy clears `no_new_privs` and ships a setuid `newuidmap`, so it is a separate launch policy and stays `unverified` in Flow until it has its own canary run.

### Agent user (`1000:1000`)

Tools keep the numeric user `1000:1000`, with `HOME=/home/agent`, so files they create on Nexus drives are owned `1000:1000` rather than `root:root`.

- **Identity:** `agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash` in `/etc/passwd` and `agent:x:1000:` in `/etc/group`, so `id -un`, `ssh`, `git`, `mise`, `go`, and `npm` resolve UID/GID `1000` cleanly. `fedora-minimal:45` has no `shadow-utils`, so the entries are appended idempotently (the build fails if UID or GID `1000` is already taken by another name).
- **Why numeric:** Nexus (`internal/infra/containerd/spec.go`, `parseNumericUser`) reads the image config `User` without mounting the rootfs and accepts only numeric `UID` or `UID:GID`. A named `USER agent` fails container creation, and a bare `USER 1000` leaves the GID at `0`. `Exec`, `ExecStream`, and `ExecConsole` copy `spec.Process`, and `Recreate` re-reads the image `User`, so `1000:1000` applies on start, exec, and recreate. This matches Nexus drive subvolumes, `*-secrets/client.key` (`0600`), and `/srv/workfort/auth*` (`0700`), which are owned by host `1000:1000`.
- **Ownership:** `/home/agent` (`0755`), `/state`, and `/workspace` are owned `1000:1000` in `acp` and `native`. So are the empty folders `/state/claude`, `/state/gemini`, `/state/copilot`, and `/state/grok` (`0700`): a new Docker named volume mounted on one of them takes its owner from the image. `/etc/adjutant` and `/usr/local/bin/*` stay root-owned and world-readable (`0755`/`0644`). In `tools-updater`, `/home/agent` and `/opt/workfort/tools` are owned `1000:1000`, still with `umask 0022` and `a+rX` for NFSv4.2 `root_squash` readers.
- **`PATH`:** `/opt/workfort/tools/bin:/home/agent/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin` (no `/root` entries).

### Web search key

`websearch` (Brave) needs its key in a file mounted read-only and readable by UID 1000. Never pass the key as an environment variable or in a compose file. See [`acp/README.md`](../acp/README.md#web-search-websearch).

- **With Hive** (`HIVE_URL` set): grant the agent a Hive tool account for `web-search.brave` whose `credential_source` is `{"kind": "file", "ref": "<ref>"}`, and put the plain key (not JSON) in `<ref>/api-key` on the read-only auth share (`ADJUTANT_AUTH_SHARE_DIR`, default `/run/workfort-auth`), like the other `api-key` files (decision 0062), for example `/run/workfort-auth/brave-search/api-key`. Not in `/run/secrets`, which holds only the host's mTLS material. Without a grant, or with the file missing, `websearch` exits `77` and sends nothing; the single-host paths below are not used.
- **Without Hive** (single host): mount `{"api_key": "…"}` at `/run/workfort-auth/brave-search/config.json` (or `/home/agent/.config/brave-search/config.json`). Without it, `websearch` exits `77` and agents are told they have no search account.

### Agents that need extra tools

The published images are generic. If an agent needs more tools (a browser, media tools, a language toolchain), build a local image `FROM` a generic release. Install as `USER 0`. For `adjutant-acp` and `adjutant-native`, end with `USER 0` (the runner drops itself to `999` and runs tools as `1000`); for `adjutant-tools-updater`, end with `USER 1000:1000`. Don't add setuid or setgid files or file capabilities, and rerun `mise run check:image` on the local image:

```dockerfile
FROM ghcr.io/work-fort/adjutant-acp:<tag>
USER 0
RUN microdnf install -y --nodocs <packages> && microdnf clean all
COPY some-tool /usr/local/bin/some-tool
RUN find / -xdev -perm /6000 ! -type l -exec chmod ug-s {} +
```

- **User:** always numeric: `USER 0` for `adjutant-acp` and `adjutant-native`, `USER 1000:1000` (with the GID) for `adjutant-tools-updater`; never `USER agent` or `USER 1000`.
- **Updates:** use a fixed release tag, and rebuild the local image for each new Adjutant release.
- **`adjutant-acp-media`:** this variant with headless Chromium and media tools was removed. `v0.37.1` is the last release that includes it. Published images stay available but get no updates.

### Migrating existing persistent VMs

VMs created from pre-`1000:1000` images need a one-time fix before switching images:

1. Update `nexus vm env` so it no longer sets `HOME=/root` or puts `/root/.local/share/mise/shims` on `PATH`. Drop those overrides (the image defaults apply) or set `HOME=/home/agent` and `/home/agent/.local/share/mise/shims`.
2. Run a one-time `chown -R 1000:1000` on existing `root:root` subtrees inside the VM's `-state` and `-workspace` drives (for example `/state/claude`, `/state/gemini`, cloned repositories under `/workspace`). Run it as root from the host or a one-off `USER 0` exec, because the new runtime user cannot take ownership of root-owned files.
3. Move or re-run anything that wrote under `/root` (such as `mise` installs in `/root/.local/share/mise`) into `/home/agent`, or reinstall it under the new `HOME`.

`adjutant-native` VMs moving to the release where the runner drops itself (wi_65ffa00d): attach a drive at `/var/lib/adjutant/state` (Flow does this for local-mode agents) and keep the old `/state` drive for the first start. The runner migrates the schedules and state values from `/state` once; files already in `/var/lib/adjutant/state` win. Without a drive there, runner state is on the root filesystem and an image update discards it.

## Switching runtimes

Every applied-profile report to Hive lists `runtimes`, the runtimes the runner serves without a new image, in
Hive's names: `["adjutant-acp"]` or `["adjutant-native"]` from a per-runtime image, both under the combined
image's supervisor. Hive decides from it whether a profile may switch the agent's runtime.

`ghcr.io/work-fort/adjutant` (built from `combined/Dockerfile`, `mise run combined:build`) holds both
`adjutant-native` and `adjutant-acp`. Its entrypoint, `/usr/libexec/adjutant/supervise`, starts the
runtime in `ADJUTANT_RUNTIME` (default `adjutant-acp` if `ADJUTANT_ACP_MODE` is set, else `adjutant-native`).
When the Hive profile names the other runtime, the
runner hands over to it, on Docker and Nexus alike, without an image swap or a Hive replacement:

- **At boot:** a runner that finds a profile (or agent record) for the other runtime writes it to
  `ADJUTANT_RUNTIME_SWITCH_FILE`, shuts down as on any stop and exits 75; the supervisor starts the other
  runner, which boots from the same profile and reports its `applied_profile_revision`. In the image,
  which starts as root, that file is always in the runner's private `/var/lib/adjutant/tmp`, whatever the
  environment says. The supervisor stays root, but uses only system programs and the runners in
  `/usr/local/bin`, and never opens the file itself: `adjutant-native` reads and deletes it as `999:999`
  without capabilities, and accepts only a plain file with exactly one runtime name. Anything else ends the
  container. With `--user 1000:1000` the file is where `ADJUTANT_RUNTIME_SWITCH_FILE` says, else in
  `/var/lib/adjutant/tmp`, else in `$ADJUTANT_STATE_DIR/run` (`/state/run`), never in `/tmp` while either is
  writable.
- **While a persistent agent waits at boot for a usable profile** (for example a missing sign-in or key): as soon
  as Hive names the other runtime, in the same way.
- **Dispatched workers:** the runtime of the [dispatch profile](../native/README.md#dispatch-profile-workers)
  decides, not the Hive profile's. A worker on the other runtime hands over before it reads Hive.
- **Provider test (`--check`):** a runner whose dispatch or Hive profile names the other runtime hands over
  without printing a report, so stdout has only the report of the runtime that ran the test. `adjutant-native`
  also hands over when `ADJUTANT_ACP_MODE` is set, there is no `HIVE_URL` and no provider is configured for it.
- **Saved with `apply_immediately: false`:** at the next turn boundary, also before a retry during a
  provider-limit (402/429) backoff, and while an `adjutant-acp` session cannot start. Before handing over, the runner saves a handoff note in Hive, which the
  other runtime resumes from: written by the agent, or, by `adjutant-native` during a backoff, a transcript of
  the latest messages it writes without a model call. `adjutant-acp` cannot write a note during a backoff (the
  conversation lives in the agent) and switches without one.
- **Saved with `apply_immediately: true`:** Hive replaces or restarts the agent as before; the new runner
  boots on the new runtime.

After a switch the supervisor drops `ADJUTANT_EXPECTED_RUNTIME` (a pin from the per-runtime image), sets
`ADJUTANT_ACTIVE_RUNTIME` for the `adjutant` and `websearch` commands (commands run with `docker exec` or
Nexus exec, which do not inherit it, fall back to the default above), and points `ADJUTANT_BOOTSTRAP_FILE` at
that runtime's bootstrap unless it is set. It gives up after `ADJUTANT_RUNTIME_SWITCH_MAX` (5) switches in a row
that each lasted under 30 seconds.

`ghcr.io/work-fort/adjutant-native` and `ghcr.io/work-fort/adjutant-acp` are still published unchanged. They
cannot switch: they refuse a profile for the other runtime, as before. Move an agent to
`ghcr.io/work-fort/adjutant` (with `ADJUTANT_RUNTIME` set to its current runtime) to make it switchable.
