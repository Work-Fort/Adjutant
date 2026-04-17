# Remaining Work — Adjutant

Tracks known bugs and follow-ups across adjutant runtime variants. Items are roughly priority-ordered within each section.

---

## Open

### Bugs
- [ ] **Boot-time DNS race in entrypoint.sh** — `claude-cli/entrypoint.sh` does a single `curl` to `http://${HIVE_HOST}:${HIVE_PORT}/v1/agents/me` on startup. On a cold start after Nexus daemon restart, CoreDNS may not be answering yet; the curl fails, the entrypoint exits 1, and Nexus's restart-policy backoff takes over. Its view of the VM can then drift from containerd's actual task state. Fix: wrap the fetch in a bounded retry (10 attempts, 2s apart) so a ~20s DNS-warmup is tolerated.

### Docs
- [ ] **Supersede the old codex `vm-claude-code-setup.md` guide** — That guide (in the now-archived Codex) teaches readers to put the sharkfin/hive bridge token in the MCP server `args` array, which leaks secrets via `/proc/<pid>/cmdline`, `ps -ef`, and shell history. Adjutant is the active owner of agent deployment guidance going forward. Write an equivalent guide under `docs/` here that uses the `env` block pattern (`SHARKFIN_API_KEY`, `HIVE_PASSPORT_TOKEN`) — which is what `claude-cli/entrypoint.sh` already generates — and link to it from the root `README.md`.
