# SPDX-License-Identifier: Apache-2.0

# Adjutant agent runtime image.
#
# Proprietary-free Debian slim image bundling the Sharkfin and Hive MCP bridges
# behind a small entrypoint + responder loop. The `claude` CLI is expected at
# runtime via a shared tools mount at $ADJUTANT_TOOLS_DIR/bin (populated by
# adjutant-tools-updater) or opt-in runtime bootstrap when
# ADJUTANT_RUNTIME_INSTALL_CLAUDE=1.

ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.33.0
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.10.1

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive

FROM debian:bookworm-slim

# - ca-certificates: HTTPS to Hive, Sharkfin, and model endpoints.
# - bash: Claude Code's Bash tool requires a real bash, not dash/sh.
# - curl + git + openssh-client: curl installs mise / probes Hive; git and ssh
#   handle repository clones and pushes.
# - jq: entrypoint parses /v1/agents/me JSON to extract model + runtime.
RUN apt-get update && apt-get install -y --no-install-recommends \
      bash \
      ca-certificates \
      curl \
      git \
      jq \
      openssh-client \
    && rm -rf /var/lib/apt/lists/*

ENV SHELL=/bin/bash
ENV GIT_TERMINAL_PROMPT=0
ENV GIT_CONFIG_NOSYSTEM=1

# mise — project-level toolchain + task runner.
RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh

ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV MISE_TRUSTED_CONFIG_PATHS=/root
ENV PATH=/opt/workfort/tools/bin:/root/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

# MCP bridges copied from their multi-arch GHCR release images.
COPY --from=sharkfin /usr/local/bin/sharkfin /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive     /usr/local/bin/hive
RUN chmod 755 /usr/local/bin/sharkfin /usr/local/bin/hive

# Bootstrap prompt + scripts + shared tools mount point.
RUN mkdir -p /etc/adjutant /state /opt/workfort/tools/bin
COPY bootstrap.md   /etc/adjutant/bootstrap.md
COPY entrypoint.sh  /usr/local/bin/adjutant-entrypoint
COPY agent-loop.sh  /usr/local/bin/agent-loop
RUN chmod 755 /usr/local/bin/adjutant-entrypoint /usr/local/bin/agent-loop

# /root holds the runtime-generated .claude.json and Claude's mounted
# credentials. /var/log/adjutant.log accumulates loop output.
WORKDIR /root

ENTRYPOINT ["/usr/local/bin/adjutant-entrypoint"]
