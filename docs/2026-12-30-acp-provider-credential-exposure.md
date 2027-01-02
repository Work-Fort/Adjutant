<!-- SPDX-License-Identifier: Apache-2.0 -->

# ACP provider credentials and the provider's own tool subprocesses

Work item `wi_bf42e928` (origin `#workfort-architecture#898`, `#902`, `#903`). This is a design and verification note. It changes no ACP permissions. Any mitigation below needs its own security design approval before it is built.

Related: runner-vs-tool isolation `wi_b3fc4cb1` (which treats provider sign-ins as tool-owned), the no-Docker desktop proposal `wi_029f0594`, [`tos-compliance.md`](tos-compliance.md), [`2026-04-17-per-agent-claude-credentials.md`](2026-04-17-per-agent-claude-credentials.md).

## Limitation

`adjutant-acp` starts the external provider CLI (`claude-agent-acp`, `agy`, `copilot`, `grok`) with `acpclient.Start` → `spawn.Tool`, as the tool user (UID `1000`) in its own process group. The runner gives the agent no ACP `fs` or `terminal` capability (`wi_b3fc4cb1 §4`), so the provider runs its Bash, edit and MCP tools itself, as children in the same UID `1000` process tree.

The provider has to authenticate, so its credential is in that process tree too. Every tool subprocess the model starts runs as the same user as the provider. It can read:

- any file the provider can read, and
- the provider process's environment, either inherited or through `/proc/<ppid>/environ` (same UID; observed with a fake provider, see below).

Moving the whole tree into a container or microVM protects the host. It does not separate the provider's login from the provider's tools.

`adjutant-native` is *designed* not to have this limitation: the provider credential stays in the runner (UID `999`, `PR_SET_DUMPABLE=0`), and `spawn.Tool` children (UID `1000`) never get it. Two qualifications (`#adjutant#2346`):

- **Rolled out with `wi_65ffa00d` and `wi_fb723ad1`.** Earlier images used an interim start step (`wi_67154c95`), which ran the runner itself as `1000:1000`, so runner and tools shared UID `1000` in `adjutant-native` too. Since `wi_65ffa00d` the `adjutant-native` image starts the runner as root and it drops itself to `999`; since `wi_fb723ad1` the `adjutant-acp` and combined images do the same. Images before those releases still expose the credential in the same way as in ACP. **For ACP the split changes nothing about this limitation:** it protects the runner's own state and secrets, but the provider CLI runs as `1000` next to its tools and its folders belong to `1000`.
- **A UID split alone does not prove isolation.** Every model-directed file operation must also run with tool privileges. One read by the runner on the model's behalf, or one credential file descriptor that a tool inherits, defeats the split. At `e1cb3c4` the code paths look right (`bash` runs through `spawn.Tool`, `view_image` reads through the `spawn.ReadFile` helper as the tool user, and the only runner-side tool interceptor is replay). But "verified" is kept for a **pinned build** where these paths, the absence of inherited descriptors and the behaviour after a token refresh and a runner restart were checked on a canary worker with the split active. Until then, `adjutant-native` isolation is *designed*, not *verified*.

## Threat model (`#adjutant#2344`, `#adjutant#2351`)

The threat model assumes hostile prompts, hostile repository content and tool output, and arbitrary code execution in the tool guest. It protects the access token **and** the refresh token: at login, at refresh, in errors and diagnostics, and across restarts. Each harness is judged against two tiers that ask for different things:

- **Tier 1: safe against hostile tools.** Code the model runs cannot read, reuse or exfiltrate the provider credential. The signed-in provider CLI is trusted. It must then never load configuration, hooks or plugins that the guest controls, and it must never read files for the model with its own privileges.
- **Tier 2: safe against a compromised CLI.** Even a provider CLI that a prompt or a dependency has taken over cannot get the token. Only external authentication gives this: a broker outside the CLI holds the credential, picks the upstream and the account itself, refuses redirects and arbitrary forwarding, and never returns the credential in a response or a diagnostic. The guest still keeps a scoped ability to *make calls* through the broker while the session runs.

Either tier needs **three** isolation domains, not two:

| Domain | Holds | Must not get |
|---|---|---|
| Runner (UID `999`) | runner state, control-plane credentials (Flow, Sharkfin, Hive, trace capability), and, in Tier 2, the provider credential or its broker | nothing from the other two domains is trusted |
| Signed-in provider CLI | its own provider credential (Tier 1 only) and a narrow tool channel to the runner | the runner's UID, privileges, state or control-plane credentials |
| Tool guest | the workspace and tool-owned credentials (`GH_TOKEN`, `GITHUB_TOKEN`) | the provider credential, the CLI's process, configuration or memory, and any runner state |

Today `adjutant-acp` has two domains, and the CLI and the tool guest are the same one (UID `1000`). So **no ACP harness meets Tier 1 today**. A gateway (below) can enforce only the calls that actually cross it: a tool path that stays inside the CLI's domain is not checked.

## Exposure matrix

This section keeps two things apart: what a **fake** provider CLI showed in a test, and what operators should **assume** about the real CLIs, which were not run.

### Observed: fake provider CLI, unprivileged test

`TestACPProviderCredentialExposure` (`acp/cmd/adjutant-acp/credexposure_test.go`) uses **dummy credentials only**. It runs the session-start steps (`syncWorkerCredentials`, `prepareAgent`, `agentSecretEnv`, then `acpclient.StartForCheck` with the profile's account and model drops, `cfg.AccountEnv()` and `cfg.ModelEnv()`, as `main.go` does). It differs from a real session start in that every case is a profile config, no tool bindings are added (`bindings.Environ`), the runner environment is a synthetic one (below, filtered by the `spawn.Tool` allowlist) and no agent log is recorded.

The test body runs in a re-executed helper process with an explicit minimal environment: a fixed system `PATH`, a temporary `HOME` and `TMPDIR`, and the empty temp folders the package's `TestMain` sets. Nothing from the developer's or CI's environment (other providers' settings, authenticated proxies) reaches the runner or the provider CLI. The parent sets allowlisted synthetic sentinels (`HTTPS_PROXY`, `OPENAI_API_KEY`); the helper fails if its environment holds a name it was not given or the sentinel, and the fake provider records whether its environment holds the sentinel. Production spawn code is unchanged.

A fake provider CLI then starts tool subprocesses the way a provider's Bash tool might:

- one inherits the provider's environment;
- one with a cleared environment (`env -i`) reads `/proc/$PPID/environ`;
- one with a cleared environment reads the credential file.

Each probe matches the dummy marker in memory and writes only a `0`/`1` result. No environment, `/proc` content or file content is written to disk. The test also sets unrelated ambient sentinels in `GH_TOKEN` and `GITHUB_TOKEN` and fails if any dummy secret or sentinel appears anywhere in the probe output. A malformed probe line fails the test by line number only, never by content.

Results at `master` `e1cb3c4` (2026-12-30), fake provider only (Grok rows added 2027-01-02):

| ACP login mode | Credential handed to UID 1000 | Inherited env | `/proc/$PPID/environ` (cleared child) | Credential file |
|---|---|---|---|---|
| Claude OAuth (`ClaudeCredentialsFile`) | `<ClaudeConfigDir>/.credentials.json` (`0600`), `CLAUDE_CONFIG_DIR` in env | no (path only) | no (path only) | **yes**: `accessToken`, plus `refreshToken` if the shared source has one |
| Claude API key (`AnthropicAPIKey`) | `ANTHROPIC_API_KEY` in env | **yes** | **yes** | no |
| Antigravity OAuth (`GeminiTokenFile`) | `<GeminiDir>/antigravity-cli/antigravity-oauth-token` (`0600`) | no | no | **yes** |
| GitHub Copilot (`CopilotGitHubTokenFile` / `CopilotGitHubToken`) | `COPILOT_GITHUB_TOKEN` in env | **yes** | **yes** | no for the token path |
| Grok subscription (`GrokAuthFile`) | `<GrokConfigDir>/auth.json` (`0600`), `GROK_HOME` in env | no (path only) | no (path only) | **yes**: the access token; the keeper's copy has no refresh token |
| Grok API key (`XAIAPIKey`; no profile, no shared file) | `XAI_API_KEY` in env | **yes** | **yes** | no |

- **Refresh tokens.** `--auth-keeper` publishes `refreshToken`-stripped Claude copies. In those deployments a tool can read only the short-lived access token. A `ClaudeCredentialsFile` that points at a full file (for example a direct `/login` in the same sandbox) also exposes the `refreshToken`.
- **Clearing the child environment did not help the fake provider.** A child with a cleared environment still read the fake provider's environment through `/proc/$PPID/environ`. A separate quick check showed that a process which sets `PR_SET_DUMPABLE=0` on itself makes its `/proc/<pid>/environ` unreadable to a same-UID child. The runner cannot set this for the provider, because `execve` of a normal binary resets it. Whether any other condition (kernel, LSM, image settings) also blocks the read was not tested.

### Operator assumptions: real CLIs, not tested

- **Real CLIs were not run** (that needs live accounts). Whether `claude-agent-acp`, `agy`, `copilot` or `grok` clear their tools' environment, make themselves non-dumpable, or read their credential into a file tools cannot reach is unknown. Operators should **assume the worst case**: any model-run tool can read and reuse the provider sign-in, in every mode.
- **The test does not track real CLIs.** It runs only the fake provider, so a change in a real CLI (for better or worse) does not fail it. It fails only when the runner's own preparation (credential sync, env, spawn allowlist and drops) changes a row.
- **Same UID is not the same environment.** The provider and its tools have the same UID in the image whether or not the UID split is active (both are `spawn.Tool` children). That makes the test representative of the image's access rules, but it does not prove identical behaviour on the image's kernel and settings.
- **Copilot interactive sign-in.** An interactive `copilot login` writes plaintext `config.json` in `COPILOT_HOME`. Not tested; assume it is readable by tools.
- **Integrity, not just secrecy.** The same UID can also change the provider's configuration: `CLAUDE_CONFIG_DIR/settings.json`, the guard hooks in `COPILOT_HOME/hooks` and `GROK_HOME/hooks`, and the `agy` `hooks.json`. That is outside this item, but any mitigation that relies on provider-side settings gets no help from them.
- **Deliberately tool-owned.** `GH_TOKEN` and `GITHUB_TOKEN` are tool-owned by design (`wi_b3fc4cb1 §1`). This item does not change that.

## Mitigation options

| Option | Modes it could cover | Verdict |
|---|---|---|
| **A. Runner-side outbound auth proxy.** The provider gets a placeholder credential and a base URL that points at a runner-owned (UID `999`) proxy. The proxy injects the real credential. | Claude API key only (`ANTHROPIC_BASE_URL`; Console API keys are not OAuth sessions). Copilot would need a reviewed GitHub ToS entry and a base-URL override for its token exchange. No such override is known. | **Viable for Claude API key only**, and only as a partial fix. The proxy is reachable from the same network namespace, so tools can still *use* the credential through it while the session runs. They can no longer *take away* a durable secret, and the proxy can pin paths, rate-limit and audit. Claude OAuth and Antigravity OAuth are **ruled out**: guardrail 1 in `tos-compliance.md` forbids a credential proxy in front of Anthropic or Google OAuth sessions. |
| **B. ACP `fs`/`terminal` delegation.** Advertise the capabilities so that tool execution comes back to the runner, which runs it as a third UID (not `999`, not the provider's). | All modes in principle. | **Not recommended now.** It covers only tools the provider routes through ACP. Built-in tools, MCP servers and hooks still run inside the provider's tree. It also brings back the runner-reads-files-for-the-agent surface that `wi_b3fc4cb1 §4` removed, and it needs a new UID, new spawn rules and per-provider proof that every exec path is delegated. |
| **C. Provider-side sandboxing** (for example Claude Code's sandbox or `permissions.deny` on the credential path). | Claude modes. | **Defense in depth only.** It is set in a config file that the same UID can rewrite (see Integrity), and it does not cover the env path or `/proc`. |
| **D. Smaller credentials.** Keep refresh tokens out of the agent's copy (already the case with `--auth-keeper` for Claude and Grok), use per-agent credentials, and prefer short-lived and narrowly scoped tokens. | All modes. | **Recommended as baseline.** It does not close the gap, but it bounds what a leak is worth: an access token that expires, one agent's seat. |
| **E. Use `adjutant-native`** where a provider credential must be kept from tools. | API key and ChatGPT-plan workloads. | **Recommended target** where this isolation is a requirement, once the UID split is active and verified on a pinned build (see Limitation). The runner holds the credential (UID `999`, non-dumpable) and tools never see it. |

## Gateway feasibility per harness (`#adjutant#2347`)

The question in `#adjutant#2347`: give Claude or Antigravity *our* functions, so that every Bash call and every other call the agent makes goes through an Adjutant gateway that can check it. That is the split-tools design (Tier 1) with option B as the transport. It works only if the provider CLI **cannot** run anything except through those functions, so that disabling its built-in tools, MCP servers, hooks and plugins is enforced, not just configured. The second column asks whether the provider *supports* authentication through a broker. A CLI that merely accepts a custom base URL does not count (`#adjutant#2346`).

"No guarantee" means support is unknown or unverified at a pinned CLI version. It is never a reason to fall back to a shared credential.

| Harness | Force all tool execution through our gateway (Tier 1) | Supported external auth broker (Tier 2) | Tier 1 today | Tier 2 today |
|---|---|---|---|---|
| Claude ACP, OAuth | **No guarantee.** `claude-agent-acp` can use ACP `fs`/`terminal` and MCP tools, but whether built-in tools, hooks and plugins can all be turned off, and stay off when the guest can write settings, is unverified. | **No.** A custom base URL exists, but a proxy in front of an Anthropic OAuth session is ruled out (`tos-compliance.md` guardrail 1). | No | No |
| Claude ACP, API key | Same as Claude OAuth: **no guarantee**. | **Possible.** `ANTHROPIC_BASE_URL` is a documented gateway setting for Console API keys (option A). The broker must pin the upstream and paths and never echo the key. Not built. | No | No |
| Antigravity ACP (`agy`), OAuth | **No guarantee.** No verified way to route all of its tool execution through the client or to turn off its built-in tools and `hooks.json`. | **No.** No supported broker is known, and a proxy in front of a Google OAuth session is ruled out (guardrail 1). | No | No |
| GitHub Copilot ACP | **No guarantee.** Same unknowns, plus the hooks in `COPILOT_HOME` that the same UID can write. | **No guarantee.** No known override for its token exchange, and no reviewed ToS entry. | No | No |
| Grok ACP, subscription | **No guarantee.** The CLI runs its shell tool itself and does not ask the client; the guard hook is in `GROK_HOME`, which the same UID can write. | **No.** A proxy in front of an xAI subscription sign-in is ruled out (guardrail 1). | No | No |
| `adjutant-native` | **Yes by design.** There is no provider CLI: the runner *is* the gateway, and every tool is an Adjutant function run through `spawn.Tool`. | Not applicable. The runner holds the credential itself, and a compromised runner is outside this model. | **Designed** (the split is active on shipped images), **verified** only on a pinned, canary-checked build | Not applicable |

So the gateway idea is sound, but within ACP it gives a guarantee only for a harness where we can prove that every exec path crosses the gateway, and today we can prove that for none of them. It also needs the three domains above: if the CLI keeps UID `1000` next to the tools, the gateway checks only the calls the CLI chooses to send it. `adjutant-native` is that design already, which is why it is the recommended route.

## Recommendation

1. Document the limitation for operators: with ACP, assume that any model-run tool can read and reuse the provider sign-in, in every mode.
2. Point workloads that need provider-credential-vs-tool isolation (untrusted repos, untrusted prompts, multi-user pools) at `adjutant-native` (option E). Until the runner's drop to UID `999` is active and verified on a pinned build after a canary run (including token refresh and restart), say "designed", not "isolated", and treat such a workload as having no guarantee.
3. Any ACP gateway work (`#adjutant#2347`) starts with a per-harness proof that every exec path crosses the gateway, and with a separate UID for the provider CLI that does not share the runner's privileges or the tools' UID. A harness without that proof stays "no guarantee".
4. For Claude OAuth on ACP, distribute only through `--auth-keeper` (refresh token stripped, option D). Flag a full `.credentials.json` that reaches a worker as weaker.
5. If the Claude API key mode on ACP has to stay for isolated workloads, design option A as a separate item: a Unix-socket proxy owned by the runner, with paths pinned to `/v1/messages`. It needs security design approval.
6. Keep `TestACPProviderCredentialExposure` as the record of the observed (fake provider) matrix. A change in the runner's spawn, env or credential-sync path that alters a row fails the test, and the test and this document then change together. It does not track real provider CLIs.
