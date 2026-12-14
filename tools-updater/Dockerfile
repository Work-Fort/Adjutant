# SPDX-License-Identifier: Apache-2.0

# Adjutant shared tools updater image.
#
# Proprietary-free Fedora 45 minimal + Node 22 image containing modular updater
# scripts that install and update external agent CLIs (Claude Code, agy,
# claude-agent-acp, voidable and sharkfin; opt-in allot-push) into a shared runtime volume ($ADJUTANT_TOOLS_DIR, default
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
      xz \
    && microdnf clean all \
    && rm -rf /var/cache/dnf /var/cache/yum \
    && mkdir -p /etc/ssl/certs \
    && { [ -e /etc/ssl/certs/ca-certificates.crt ] || ln -s /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/certs/ca-certificates.crt; }

ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
# allot-push stays opt-in (append ,allot-push to TOOLS_ENABLED) until
# KazW/allot Slice 5 ships a release artifact.
ENV TOOLS_ENABLED=claude,agy,claude-agent-acp,voidable,sharkfin
ENV UPDATE_INTERVAL=0
ENV TOOLS_HANDLERS_DIR=/usr/local/lib/adjutant-tools-updater/tools

COPY entrypoint.sh /usr/local/bin/adjutant-tools-updater
COPY tools/        /usr/local/lib/adjutant-tools-updater/tools/
RUN chmod 755 /usr/local/bin/adjutant-tools-updater /usr/local/lib/adjutant-tools-updater/tools/*.sh \
 && mkdir -p /opt/workfort/tools/bin \
 && chmod 755 /opt/workfort/tools /opt/workfort/tools/bin

ENTRYPOINT ["/usr/local/bin/adjutant-tools-updater"]
