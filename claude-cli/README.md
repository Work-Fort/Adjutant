# Adjutant — Claude CLI variant

Image tag: `adjutant-claude-cli:local`

Runs the official Anthropic Claude Code CLI inside the container. Per iteration of the responder loop, a fresh `claude -p` invocation:

1. Reads the bootstrap prompt (`/etc/adjutant/bootstrap.md`).
2. Calls `hive.get_provisioning` to fetch identity + role document + memory.
3. Calls `sharkfin.wait_for_messages` (60s timeout) to block for input.
4. Responds per the role document's rules and exits.

The outer shell loop then re-invokes `claude -p` for the next iteration. Claude itself has no memory between iterations — that's intentional; Hive is the source of truth.

## What's in the image

- Alpine 3.20 base
- `gcompat` (glibc shim for the Go bridge binaries)
- `nodejs` + `npm` (Claude Code CLI is a Node package)
- `bash` + `SHELL=/bin/bash` (Claude's Bash tool needs real bash, not busybox sh)
- `curl`, `git`
- `mise` (so agents can run project tasks with the usual WorkFort convention)
- `/usr/local/bin/sharkfin` — Sharkfin MCP bridge binary
- `/usr/local/bin/hive` — Hive MCP bridge binary
- `@anthropic-ai/claude-code` globally via npm

## What Claude can do inside

The loop's `claude -p` runs with `--allowedTools`:

- `mcp__sharkfin__*` — all sharkfin MCP tools
- `mcp__hive__*` — all hive MCP tools
- `Read`, `Edit`, `Write`, `Bash` — filesystem and shell access inside the container

No internet tools are enabled by default; role documents can whitelist more if needed.

## Signal handling

The loop script runs as PID 1 and installs a `SIGTERM`/`SIGINT` trap that forwards to the current `claude` child, so `nexusctl vm stop` returns in seconds rather than waiting out the full `wait_for_messages` timeout.
