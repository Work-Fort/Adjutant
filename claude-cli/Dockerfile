# SPDX-License-Identifier: GPL-3.0-or-later

# Adjutant agent runtime image.
#
# Bakes the Anthropic Claude Code CLI plus the Sharkfin and Hive MCP bridges
# behind a small entrypoint + responder loop. Per-agent identity, credentials,
# and behavior come at runtime via env + Hive provisioning — the image itself
# is role-agnostic.

ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.29.1
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.9.0

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive

FROM alpine:3.20

# - gcompat: glibc shim for the Sharkfin/Hive Go binaries (built without CGO
#   but linked against glibc symbols Alpine's musl doesn't provide).
# - nodejs/npm: required by the Claude Code CLI.
# - ca-certificates: HTTPS to api.anthropic.com.
# - bash: Claude Code's Bash tool requires a real bash, not just /bin/sh —
#   it errors "No suitable shell found" when invoked against busybox sh.
# - curl + git: curl installs mise; git is how mise fetches most project tool
#   toolchains and how agents will clone repos they're assigned to work on.
# - jq: entrypoint parses /v1/agents/me JSON to extract model + runtime.
RUN apk add --no-cache gcompat nodejs npm ca-certificates bash curl git jq \
 && npm install -g @anthropic-ai/claude-code \
 && rm -rf /root/.npm

ENV SHELL=/bin/bash
ENV GIT_TERMINAL_PROMPT=0
ENV GIT_CONFIG_NOSYSTEM=1

# mise — project-level toolchain + task runner. WorkFort convention is to
# drive builds/tests/deploys via `mise run <task>`, so an agent assigned to
# a repo needs mise on PATH to get anything done.
RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh

ENV MISE_TRUSTED_CONFIG_PATHS=/root
ENV PATH=/root/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

# MCP bridges copied from their multi-arch GHCR release images.
COPY --from=sharkfin /usr/local/bin/sharkfin /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive     /usr/local/bin/hive
RUN chmod 755 /usr/local/bin/sharkfin /usr/local/bin/hive

# Bootstrap prompt + scripts.
RUN mkdir -p /etc/adjutant
COPY bootstrap.md   /etc/adjutant/bootstrap.md
COPY entrypoint.sh  /usr/local/bin/adjutant-entrypoint
COPY agent-loop.sh  /usr/local/bin/agent-loop
RUN chmod 755 /usr/local/bin/adjutant-entrypoint /usr/local/bin/agent-loop

# /root holds the runtime-generated .claude.json and Claude's mounted
# credentials. /var/log/adjutant.log accumulates loop output.
WORKDIR /root

ENTRYPOINT ["/usr/local/bin/adjutant-entrypoint"]
