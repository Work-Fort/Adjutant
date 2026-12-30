<!-- SPDX-License-Identifier: Apache-2.0 -->

# ACP provider credentials and the provider's own tool subprocesses

Work item `wi_bf42e928` (origin `#workfort-architecture#898`, `#902`, `#903`). This is a design and verification note. It changes no ACP permissions. Any mitigation below needs its own security design approval before it is built.

Related: runner-vs-tool isolation `wi_b3fc4cb1` (which treats provider sign-ins as tool-owned), the no-Docker desktop proposal `wi_029f0594`, [`tos-compliance.md`](tos-compliance.md), [`2026-04-17-per-agent-claude-credentials.md`](2026-04-17-per-agent-claude-credentials.md).

## Limitation

`adjutant-acp` starts the external provider CLI (`claude-agent-acp`, `agy`, `copilot`) with `acpclient.Start` → `spawn.Tool`, as the tool user (UID `1000`) in its own process group. The runner gives the agent no ACP `fs` or `terminal` capability (`wi_b3fc4cb1 §4`), so the provider runs its Bash, edit and MCP tools itself, as children in the same UID `1000` process tree.

The provider has to authenticate, so its credential is in that process tree too. Every tool subprocess the model starts runs as the same user as the provider. It can read:

- any file the provider can read, and
- the provider process's environment, either inherited or through `/proc/<ppid>/environ` (same UID, dumpable process).

Moving the whole tree into a container or microVM protects the host. It does not separate the provider's login from the provider's tools.

`adjutant-native` does not have this limitation. The provider credential stays in the runner (UID `999`, `PR_SET_DUMPABLE=0`), and `spawn.Tool` children (UID `1000`) never get it.

## Exposure matrix (verified)

`TestACPProviderCredentialExposure` (`acp/cmd/adjutant-acp/credexposure_test.go`) checks this matrix with **dummy credentials only**. It prepares the agent the same way a session start does (`syncWorkerCredentials`, `prepareAgent`, `agentSecretEnv`, `acpclient.StartForCheck`). A fake provider CLI then starts tool subprocesses the way a provider's Bash tool does:

- one inherits the provider's environment;
- one with a scrubbed environment (`env -i`) reads `/proc/$PPID/environ`;
- one with a scrubbed environment reads the credential file.

Results at `master` `e1cb3c4` (2026-12-30):

| ACP login mode | Credential handed to UID 1000 | Inherited env | `/proc/$PPID/environ` (scrubbed child) | Credential file |
|---|---|---|---|---|
| Claude OAuth (`ClaudeCredentialsFile`) | `<ClaudeConfigDir>/.credentials.json` (`0600`), `CLAUDE_CONFIG_DIR` in env | no (path only) | no (path only) | **yes**: `accessToken`, plus `refreshToken` if the shared source has one |
| Claude API key (`AnthropicAPIKey`) | `ANTHROPIC_API_KEY` in env | **yes** | **yes** | no |
| Antigravity OAuth (`GeminiTokenFile`) | `<GeminiDir>/antigravity-cli/antigravity-oauth-token` (`0600`) | no | no | **yes** |
| GitHub Copilot (`CopilotGitHubTokenFile` / `CopilotGitHubToken`) | `COPILOT_GITHUB_TOKEN` in env | **yes** | **yes** | no for the token path. An interactive `copilot login` writes plaintext `config.json` in `COPILOT_HOME` (not tested with a real CLI) |

Notes:

- **Same in the image.** The provider and its tools have the same UID whether or not the UID split is active (both are `spawn.Tool` children), so the unprivileged test gives the same result as the image.
- **Refresh tokens.** `--auth-keeper` publishes `refreshToken`-stripped Claude copies. In those deployments a tool can read only the short-lived access token. A `ClaudeCredentialsFile` that points at a full file (for example a direct `/login` in the same sandbox) also exposes the `refreshToken`.
- **Scrubbing child env is not enough.** The test shows that even when a provider CLI clears its children's environment, a scrubbed child still reads the parent's environment through `/proc/$PPID/environ`. That read fails only if the provider process is non-dumpable. A quick check confirms it: with `PR_SET_DUMPABLE=0`, `/proc/<pid>/environ` is `root:root 0400` and the read fails. The runner cannot set this for the provider, because `execve` of a normal binary resets dumpable to 1. Only the provider CLI could set it on itself.
- **Process memory.** For the same reason, a same-UID tool can usually read a dumpable provider's memory (`/proc/<pid>/mem`, `ptrace`), and with it any loaded token, in every mode. This was not tested. It follows from the same kernel access check (`PTRACE_MODE_ATTACH`; the test VM's kernel has no Yama `ptrace_scope`).
- **Integrity, not just secrecy.** The same UID can also change the provider's configuration: `CLAUDE_CONFIG_DIR/settings.json`, the guard hooks in `COPILOT_HOME/hooks` and the `agy` `hooks.json`. That is outside this item, but any mitigation that relies on provider-side settings gets no help from them.
- **Deliberately tool-owned.** `GH_TOKEN` and `GITHUB_TOKEN` are tool-owned by design (`spawn.toolAllow`). This item does not change that.
- **Not tested.** Real provider CLIs were not run: that would need live accounts. Whether `claude`, `agy` or `copilot` scrub their tool environment, or make themselves non-dumpable, is not verified. The matrix assumes the worst case, which is also what the fake CLI shows.

## Mitigation options

| Option | Modes it could cover | Verdict |
|---|---|---|
| **A. Runner-side outbound auth proxy.** The provider gets a placeholder credential and a base URL that points at a runner-owned (UID `999`) proxy. The proxy injects the real credential. | Claude API key only (`ANTHROPIC_BASE_URL`; Console API keys are not OAuth sessions). Copilot would need a reviewed GitHub ToS entry and a base-URL override for its token exchange. No such override is known. | **Viable for Claude API key only**, and only as a partial fix. The proxy is reachable from the same network namespace, so tools can still *use* the credential through it while the session runs. They can no longer *take away* a durable secret, and the proxy can pin paths, rate-limit and audit. Claude OAuth and Antigravity OAuth are **ruled out**: guardrail 1 in `tos-compliance.md` forbids a credential proxy in front of Anthropic or Google OAuth sessions. |
| **B. ACP `fs`/`terminal` delegation.** Advertise the capabilities so that tool execution comes back to the runner, which runs it as a third UID (not `999`, not the provider's). | All modes in principle. | **Not recommended now.** It covers only tools the provider routes through ACP. Built-in tools, MCP servers and hooks still run inside the provider's tree. It also brings back the runner-reads-files-for-the-agent surface that `wi_b3fc4cb1 §4` removed, and it needs a new UID, new spawn rules and per-provider proof that every exec path is delegated. |
| **C. Provider-side sandboxing** (for example Claude Code's sandbox or `permissions.deny` on the credential path). | Claude modes. | **Defense in depth only.** It is set in a config file that the same UID can rewrite (see Integrity), and it does not cover the env path or `/proc`. |
| **D. Smaller credentials.** Keep refresh tokens out of the agent's copy (already the case with `--auth-keeper` for Claude), use per-agent credentials, and prefer short-lived and narrowly scoped tokens. | All modes. | **Recommended as baseline.** It does not close the gap, but it bounds what a leak is worth: an access token that expires, one agent's seat. |
| **E. Use `adjutant-native`** where a provider credential must be kept from tools. | API key and ChatGPT-plan workloads. | **Recommended** where this isolation is a requirement. The runner holds the credential (UID `999`, non-dumpable) and tools never see it. |

## Recommendation

1. Document the limitation for operators: with ACP, assume that any model-run tool can read and reuse the provider sign-in, in all four modes.
2. Point workloads that need provider-credential-vs-tool isolation (untrusted repos, untrusted prompts, multi-user pools) at `adjutant-native` (option E).
3. For Claude OAuth on ACP, distribute only through `--auth-keeper` (refresh token stripped, option D). Flag a full `.credentials.json` that reaches a worker as weaker.
4. If the Claude API key mode on ACP has to stay for isolated workloads, design option A as a separate item: a Unix-socket proxy owned by the runner, with paths pinned to `/v1/messages`. It needs security design approval.
5. Keep `TestACPProviderCredentialExposure` as the current record of the matrix. A change in a provider, spawn or auth path that alters a row fails the test, and the test and this document then change together.
