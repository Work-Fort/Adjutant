# Remaining Work — Adjutant

Tracks known bugs and follow-ups across adjutant runtime variants. Items are roughly priority-ordered within each section.

---

## Open

### Bugs
- [ ] **Boot-time DNS race in entrypoint.sh** — `claude-cli/entrypoint.sh` does a single `curl` to `http://${HIVE_HOST}:${HIVE_PORT}/v1/agents/me` on startup. On a cold start after Nexus daemon restart, CoreDNS may not be answering yet; the curl fails, the entrypoint exits 1, and Nexus's restart-policy backoff takes over. Its view of the VM can then drift from containerd's actual task state. Fix: wrap the fetch in a bounded retry (10 attempts, 2s apart) so a ~20s DNS-warmup is tolerated.
