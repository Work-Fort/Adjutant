# SPDX-License-Identifier: Apache-2.0

# Adjutant shared tools updater image.
#
# Proprietary-free Node 22 Debian slim image containing modular updater scripts
# that install and update external agent CLIs (Claude Code, agy, and
# claude-agent-acp) into a shared runtime volume ($ADJUTANT_TOOLS_DIR, default
# /opt/workfort/tools) with world-readable/executable permissions (umask 0022,
# 0755/0644) for NFSv4.2 root_squash exports and zero baked proprietary binaries.

FROM node:22-bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
      bash \
      ca-certificates \
      curl \
      tar \
      gzip \
      xz-utils \
      jq \
      coreutils \
    && rm -rf /var/lib/apt/lists/*

ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV TOOLS_ENABLED=claude,agy,claude-agent-acp
ENV UPDATE_INTERVAL=0
ENV TOOLS_HANDLERS_DIR=/usr/local/lib/adjutant-tools-updater/tools

COPY entrypoint.sh /usr/local/bin/adjutant-tools-updater
COPY tools/        /usr/local/lib/adjutant-tools-updater/tools/
RUN chmod 755 /usr/local/bin/adjutant-tools-updater /usr/local/lib/adjutant-tools-updater/tools/*.sh \
 && mkdir -p /opt/workfort/tools/bin \
 && chmod 755 /opt/workfort/tools /opt/workfort/tools/bin

ENTRYPOINT ["/usr/local/bin/adjutant-tools-updater"]
