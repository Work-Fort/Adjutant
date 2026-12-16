# SPDX-License-Identifier: Apache-2.0

# Adjutant ACP runner image with headless Chromium + media toolchain.
# Build from repository root: docker build -f acp-media/Dockerfile .

# Keep these four lines the same in all Dockerfiles (checked by: mise run check:bundled-tools).
ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.69.1
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.24.1
ARG COMBINE_IMAGE=ghcr.io/work-fort/combine:v0.12.5
ARG FLOW_IMAGE=ghcr.io/work-fort/flow:v0.36.0
ARG RESVG_VERSION=0.51.0

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src
COPY acp/go.mod ./
COPY acp/ .
ARG TARGETOS
ARG TARGETARCH
# Release shown as adjutant_version in Sharkfin.
ARG ADJUTANT_VERSION=
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${ADJUTANT_VERSION}" -o /out/adjutant-acp ./cmd/adjutant-acp

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive
FROM ${COMBINE_IMAGE} AS combine
FROM ${FLOW_IMAGE} AS flow

FROM registry.fedoraproject.org/fedora-minimal:45
ARG TARGETARCH
ARG RESVG_VERSION

RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 \
      alsa-lib \
      at-spi2-atk \
      atk \
      bash \
      ca-certificates \
      cairo \
      catatonit \
      chromium-headless \
      coreutils \
      cups-libs \
      curl \
      diffutils \
      fd-find \
      ffmpeg-free \
      findutils \
      gawk \
      git \
      git-lfs \
      grep \
      gzip \
      iproute \
      jq \
      liberation-sans-fonts \
      lsof \
      mesa-libgbm \
      nodejs \
      nodejs-npm \
      nspr \
      nss \
      openh264 \
      openssh-clients \
      pango \
      patch \
      procps-ng \
      python3-cairo \
      ripgrep \
      sed \
      tar \
      unzip \
      uv \
      which \
      xz \
      yq \
      zstd \
    && microdnf clean all \
    && rm -rf /var/cache/dnf /var/cache/yum \
    && mkdir -p /etc/ssl/certs \
    && { [ -e /etc/ssl/certs/ca-certificates.crt ] || ln -s /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/certs/ca-certificates.crt; } \
    && ch_bin=$(command -v chromium || command -v chromium-browser || command -v headless_shell || find /usr/lib64 /usr/lib -maxdepth 3 -type f \( -name headless_shell -o -name chromium-browser \) 2>/dev/null | head -n1) \
    && test -n "${ch_bin}" \
    && ln -sf "${ch_bin}" /usr/bin/chromium \
    && ln -sf "${ch_bin}" /usr/bin/chromium-browser \
    && catatonit_bin=$(command -v catatonit || find /usr -maxdepth 4 -type f -name catatonit 2>/dev/null | head -n1) \
    && test -n "${catatonit_bin}" \
    && ln -sf "${catatonit_bin}" /usr/local/bin/catatonit

RUN case "${TARGETARCH}" in \
      amd64) resvg_arch=x86_64; resvg_sha256=e2a3e1fd663fe4d1bb9569b8080dd86115194a47cdf3462c98bdcb2f1c453bb8 ;; \
      arm64) resvg_arch=aarch64; resvg_sha256=1446361095f6adec060b7fdab67aa41c3fc223d370fb99e3974d117c5dbe24cd ;; \
      *) echo "Unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && curl -fsSL -o /tmp/resvg.tar.gz "https://github.com/linebender/resvg/releases/download/v${RESVG_VERSION}/resvg-linux-${resvg_arch}.tar.gz" \
 && printf '%s  %s\n' "${resvg_sha256}" /tmp/resvg.tar.gz | sha256sum -c - \
 && tar -xzf /tmp/resvg.tar.gz -C /usr/local/bin resvg \
 && chmod 0755 /usr/local/bin/resvg \
 && rm -f /tmp/resvg.tar.gz

ENV SHELL=/bin/bash
ENV HOME=/home/agent
ENV GIT_TERMINAL_PROMPT=0
ENV GIT_CONFIG_NOSYSTEM=1
ENV DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent
ENV PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH=/usr/bin/chromium

RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh
ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV MISE_TRUSTED_CONFIG_PATHS=/workspace
ENV PATH=/opt/workfort/tools/bin:/home/agent/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

COPY --from=build    /out/adjutant-acp        /usr/local/bin/adjutant-acp
COPY --from=sharkfin /usr/local/bin/sharkfin   /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive       /usr/local/bin/hive
COPY --from=combine  /usr/local/bin/combine    /usr/local/bin/combine
COPY --from=flow     /usr/local/bin/flow       /usr/local/bin/flow
RUN chmod 755 /usr/local/bin/adjutant-acp /usr/local/bin/sharkfin /usr/local/bin/hive /usr/local/bin/combine /usr/local/bin/flow \
    && ln -s adjutant-acp /usr/local/bin/adjutant

# Non-root runtime user (numeric 1000:1000). Nexus parseNumericUser only
# accepts a numeric UID:GID from the image config, so the USER line below must
# stay numeric. fedora-minimal ships without shadow-utils, so the passwd/group
# entries are appended idempotently instead of via useradd/groupadd.
#
# /state/claude and /state/gemini exist so that Docker gives a new named volume
# mounted there to this user; without the folder, the volume belongs to root.
RUN set -eu; \
    if ! grep -q '^agent:' /etc/group; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/group || { echo "GID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:' >> /etc/group; \
    fi; \
    if ! grep -q '^agent:' /etc/passwd; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/passwd || { echo "UID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash' >> /etc/passwd; \
    fi; \
    mkdir -p /etc/adjutant /home/agent /state/claude /state/gemini /workspace /opt/workfort/tools/bin; \
    chown 1000:1000 /home/agent /state /state/claude /state/gemini /workspace; \
    chmod 0755 /home/agent /state /workspace /etc/adjutant; \
    chmod 0700 /state/claude /state/gemini
COPY acp/bootstrap.md /etc/adjutant/bootstrap.md
RUN chmod 0644 /etc/adjutant/bootstrap.md

USER 1000:1000

WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/catatonit", "--", "/usr/local/bin/adjutant-acp"]
