# SPDX-License-Identifier: Apache-2.0

# Adjutant native Bash-first runtime image (adjutant-native): OpenAI-compatible,
# Google Gemini, Anthropic Messages and ChatGPT/Responses backends.

# Keep these four lines the same in all Dockerfiles (checked by: mise run check:bundled-tools).
ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.132.1
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.74.0
ARG COMBINE_IMAGE=ghcr.io/work-fort/combine:v0.31.2
ARG FLOW_IMAGE=ghcr.io/work-fort/flow:v0.98.2

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
# Release shown as adjutant_version in Sharkfin.
ARG ADJUTANT_VERSION=
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${ADJUTANT_VERSION}" -o /out/adjutant-native ./cmd/adjutant-native

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive
FROM ${COMBINE_IMAGE} AS combine
FROM ${FLOW_IMAGE} AS flow

FROM registry.fedoraproject.org/fedora-minimal:45

RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 \
      android-tools \
      bash \
      ca-certificates \
      catatonit \
      coreutils \
      curl \
      diffutils \
      fd-find \
      findutils \
      gawk \
      git \
      git-lfs \
      grep \
      gzip \
      iproute \
      jq \
      lsof \
      openssh-clients \
      patch \
      procps-ng \
      ripgrep \
      sed \
      tar \
      unzip \
      which \
      xz \
      yq \
      zstd \
    && microdnf clean all \
    && rm -rf /var/cache/dnf /var/cache/yum \
    && mkdir -p /etc/ssl/certs \
    && { [ -e /etc/ssl/certs/ca-certificates.crt ] || ln -s /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/certs/ca-certificates.crt; } \
    && catatonit_bin=$(command -v catatonit || find /usr -maxdepth 4 -type f -name catatonit 2>/dev/null | head -n1) \
    && test -n "${catatonit_bin}" \
    && ln -sf "${catatonit_bin}" /usr/local/bin/catatonit

ENV SHELL=/bin/bash
ENV HOME=/home/agent
ENV GIT_TERMINAL_PROMPT=0
ENV GIT_CONFIG_NOSYSTEM=1

RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh
ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV MISE_TRUSTED_CONFIG_PATHS=/workspace
ENV PATH=/opt/workfort/tools/bin:/home/agent/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

COPY --from=build    /out/adjutant-native      /usr/local/bin/adjutant-native
COPY --from=sharkfin /usr/local/bin/sharkfin   /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive       /usr/local/bin/hive
COPY --from=combine  /usr/local/bin/combine    /usr/local/bin/combine
COPY --from=flow     /usr/local/bin/flow       /usr/local/bin/flow
# adjutant-openai is the deprecated former name, kept during the rename.
RUN chmod 755 /usr/local/bin/adjutant-native /usr/local/bin/sharkfin /usr/local/bin/hive /usr/local/bin/combine /usr/local/bin/flow \
    && ln -s adjutant-native /usr/local/bin/adjutant \
    && ln -s adjutant-native /usr/local/bin/adjutant-openai

# Non-root runtime user (numeric 1000:1000). Nexus parseNumericUser only
# accepts a numeric UID:GID from the image config, so the USER line below must
# stay numeric. fedora-minimal ships without shadow-utils, so the passwd/group
# entries are appended idempotently instead of via useradd/groupadd.
#
# /state/claude, /state/gemini and /state/copilot exist so that Docker gives a
# new named volume mounted there to this user; without the folder, the volume
# belongs to root.
RUN set -eu; \
    if ! grep -q '^agent:' /etc/group; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/group || { echo "GID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:' >> /etc/group; \
    fi; \
    if ! grep -q '^agent:' /etc/passwd; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/passwd || { echo "UID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash' >> /etc/passwd; \
    fi; \
    mkdir -p /etc/adjutant /home/agent /state/claude /state/gemini /state/copilot /workspace /opt/workfort/tools/bin; \
    chown 1000:1000 /home/agent /state /state/claude /state/gemini /state/copilot /workspace /opt/workfort/tools /opt/workfort/tools/bin; \
    chmod 0755 /home/agent /state /workspace /etc/adjutant; \
    chmod 0700 /state/claude /state/gemini /state/copilot
COPY bootstrap.md /etc/adjutant/bootstrap.md
RUN chmod 0644 /etc/adjutant/bootstrap.md

USER 1000:1000

WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/catatonit", "--", "/usr/local/bin/adjutant-native"]
