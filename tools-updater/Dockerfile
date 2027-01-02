# SPDX-License-Identifier: Apache-2.0

# Adjutant shared tools updater image.
#
# Proprietary-free Fedora 45 minimal + Node 22 image containing modular updater
# scripts that install and update external agent CLIs (Claude Code, agy,
# claude-agent-acp, voidable and sharkfin; opt-in copilot, grok, hive, flow,
# combine, starport, scope-browser, nexus, allot and allot-push) into a shared runtime volume ($ADJUTANT_TOOLS_DIR, default
# /opt/workfort/tools) with world-readable/executable permissions (umask 0022,
# 0755/0644) for NFSv4.2 root_squash exports and zero baked proprietary binaries.

FROM registry.fedoraproject.org/fedora-minimal:45

RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 \
      bash \
      ca-certificates \
      coreutils \
      curl \
      findutils \
      gzip \
      jq \
      nodejs \
      nodejs-npm \
      tar \
      util-linux-core \
      xz \
    && microdnf clean all \
    && rm -rf /var/cache/dnf /var/cache/yum \
    && mkdir -p /etc/ssl/certs \
    && { [ -e /etc/ssl/certs/ca-certificates.crt ] || ln -s /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/certs/ca-certificates.crt; }

ENV HOME=/home/agent
ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
# hive, flow, combine, starport, scope-browser, nexus and allot are opt-in (e.g.
# pinned at image build time).
# allot-push is opt-in too (append ,allot-push to TOOLS_ENABLED); it installs
# allot-push-linux-<arch>.xz from KazW/allot GitHub releases (SHA256SUMS).
ENV TOOLS_ENABLED=claude,agy,claude-agent-acp,voidable,sharkfin
ENV UPDATE_INTERVAL=0
ENV TOOLS_HANDLERS_DIR=/usr/local/lib/adjutant-tools-updater/tools

COPY entrypoint.sh /usr/local/bin/adjutant-tools-updater
COPY network.mjs   /usr/local/lib/adjutant-tools-updater/network.mjs
COPY tools/        /usr/local/lib/adjutant-tools-updater/tools/
# Shared helpers sourced by the entrypoint and the handlers (outside tools/, so
# they are never taken for a handler).
COPY lib/          /usr/local/lib/adjutant-tools-updater/lib/
RUN chmod 755 /usr/local/bin/adjutant-tools-updater /usr/local/lib/adjutant-tools-updater/tools/*.sh \
 && chmod 755 /usr/local/lib/adjutant-tools-updater/lib \
 && chmod 644 /usr/local/lib/adjutant-tools-updater/network.mjs /usr/local/lib/adjutant-tools-updater/lib/*.sh \
 && mkdir -p /opt/workfort/tools/bin
# Non-root runtime user (numeric 1000:1000). Nexus parseNumericUser only
# accepts a numeric UID:GID from the image config, so the USER line below must
# stay numeric. fedora-minimal ships without shadow-utils, so the passwd/group
# entries are appended idempotently instead of via useradd/groupadd.
RUN set -eu; \
    if ! grep -q '^agent:' /etc/group; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/group || { echo "GID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:' >> /etc/group; \
    fi; \
    if ! grep -q '^agent:' /etc/passwd; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/passwd || { echo "UID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash' >> /etc/passwd; \
    fi; \
    mkdir -p /home/agent /opt/workfort/tools/bin; \
    chown -R 1000:1000 /home/agent /opt/workfort/tools; \
    chmod -R a+rX /opt/workfort/tools; \
    chmod 0755 /home/agent /opt/workfort/tools /opt/workfort/tools/bin

USER 1000:1000
WORKDIR /home/agent

ENTRYPOINT ["/usr/local/bin/adjutant-tools-updater"]
