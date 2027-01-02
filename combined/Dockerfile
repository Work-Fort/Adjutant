# SPDX-License-Identifier: Apache-2.0

# Adjutant combined runtime image (wi_740014f0; design wi_35d4a65b): both
# adjutant-native and adjutant-acp, started by a small supervisor that runs the
# runtime the Hive profile names and switches to the other one when a saved
# profile revision changes the runtime, without another image or a Hive
# replacement. Build from the repository root:
#   docker build -f combined/Dockerfile .
# Proprietary ACP binaries (such as agy) are mounted read-only at runtime or
# layered into a private derived image rather than baked into the public image.

# Keep these five lines the same in all Dockerfiles (checked by: mise run check:bundled-tools).
ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.214.0
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.155.0
ARG COMBINE_IMAGE=ghcr.io/work-fort/combine:v0.122.0
ARG FLOW_IMAGE=ghcr.io/work-fort/flow:v0.201.1
ARG STARPORT_IMAGE=ghcr.io/work-fort/starport:v0.20.0
# Brave's search CLI for `websearch` (MPL-2.0, unmodified release binary from
# https://github.com/brave/brave-search-cli). Same in all Dockerfiles, too.
ARG BX_VERSION=1.8.0
ARG BX_SHA256_AMD64=212305787630a519506cfe7d4d33648c7f2b577cc58f2b3f6a702e852d621ea8
ARG BX_SHA256_ARM64=1534cc2dc0ca0ef9b8b0e8fbf2f4aa912d5845ff6db2e6f6056b402cae6d3dee
# Scope's CLI for a browser that a user lends to the agent (static release binary
# from https://github.com/Work-Fort/Scope). Same in all Dockerfiles, too.
ARG SCOPE_BROWSER_VERSION=0.192.0
ARG SCOPE_BROWSER_SHA256_AMD64=c965e9377b74b9ae8d3719f68b98d925a65a67039443aa4c2d9621f9ddfc1248
ARG SCOPE_BROWSER_SHA256_ARM64=f7b32b911cded737878568677dcdeb01ba77be418e041fb709f10eee8da91db1

FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
ARG TARGETOS
ARG TARGETARCH
# Release shown as adjutant_version in Sharkfin.
ARG ADJUTANT_VERSION=
WORKDIR /src/native
COPY native/go.mod native/go.sum ./
RUN go mod download
WORKDIR /src/acp
COPY acp/go.mod acp/go.sum ./
RUN go mod download
COPY native/ /src/native/
COPY acp/ /src/acp/
RUN cd /src/native && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${ADJUTANT_VERSION}" -o /out/adjutant-native ./cmd/adjutant-native
RUN cd /src/acp && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${ADJUTANT_VERSION}" -o /out/adjutant-acp ./cmd/adjutant-acp

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive
FROM ${COMBINE_IMAGE} AS combine
FROM ${FLOW_IMAGE} AS flow
FROM ${STARPORT_IMAGE} AS starport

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
      libcap \
      lsof \
      nodejs \
      nodejs-npm \
      openssh-clients \
      patch \
      procps-ng \
      ripgrep \
      sed \
      tar \
      unzip \
      util-linux \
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
ENV DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent

RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh
ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV MISE_TRUSTED_CONFIG_PATHS=/workspace
ENV PATH=/opt/workfort/tools/bin:/home/agent/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

COPY --from=build    /out/adjutant-native     /usr/local/bin/adjutant-native
COPY --from=build    /out/adjutant-acp        /usr/local/bin/adjutant-acp
COPY --from=sharkfin /usr/local/bin/sharkfin   /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive       /usr/local/bin/hive
COPY --from=combine  /usr/local/bin/combine    /usr/local/bin/combine
COPY --from=flow     /usr/local/bin/flow       /usr/local/bin/flow
COPY --from=starport /usr/local/bin/starport   /usr/local/bin/starport
# adjutant and websearch run the binary of the runtime the supervisor started
# (ADJUTANT_ACTIVE_RUNTIME, inherited by every tool the runner starts).
# adjutant-openai is the deprecated former name of adjutant-native.
COPY --chmod=0755 combined/runtime-tool.sh /usr/local/bin/adjutant
COPY --chmod=0755 combined/supervise.sh /usr/libexec/adjutant/supervise
RUN chmod 755 /usr/local/bin/adjutant-native /usr/local/bin/adjutant-acp /usr/local/bin/sharkfin /usr/local/bin/hive /usr/local/bin/combine /usr/local/bin/flow /usr/local/bin/starport \
    && ln -s adjutant /usr/local/bin/websearch \
    && ln -s adjutant-native /usr/local/bin/adjutant-openai

ARG TARGETARCH
ARG BX_VERSION
ARG BX_SHA256_AMD64
ARG BX_SHA256_ARM64
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) sum="${BX_SHA256_AMD64}" ;; \
      arm64) sum="${BX_SHA256_ARM64}" ;; \
      *) echo "no bx release for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /usr/local/bin/bx "https://github.com/brave/brave-search-cli/releases/download/v${BX_VERSION}/bx-${BX_VERSION}-linux-${TARGETARCH}"; \
    echo "${sum}  /usr/local/bin/bx" | sha256sum -c -; \
    chmod 755 /usr/local/bin/bx

ARG SCOPE_BROWSER_VERSION
ARG SCOPE_BROWSER_SHA256_AMD64
ARG SCOPE_BROWSER_SHA256_ARM64
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) sum="${SCOPE_BROWSER_SHA256_AMD64}" ;; \
      arm64) sum="${SCOPE_BROWSER_SHA256_ARM64}" ;; \
      *) echo "no scope-browser release for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    name="scope-browser-linux-${TARGETARCH}"; \
    curl -fsSL -o /tmp/scope-browser.tar.xz "https://github.com/Work-Fort/Scope/releases/download/v${SCOPE_BROWSER_VERSION}/${name}.tar.xz"; \
    echo "${sum}  /tmp/scope-browser.tar.xz" | sha256sum -c -; \
    tar -xJf /tmp/scope-browser.tar.xz -C /usr/local/bin --no-same-owner --strip-components=1 "${name}/scope-browser"; \
    rm /tmp/scope-browser.tar.xz; \
    chmod 755 /usr/local/bin/scope-browser

# Two users (design wi_b3fc4cb1): adjutant 999:999 for the runner, HOME
# /var/lib/adjutant (0700), and agent 1000:1000 for every tool. agent is in no
# group of adjutant (checked by check/image). fedora-minimal ships without
# shadow-utils, so the passwd/group entries are appended idempotently instead
# of via useradd/groupadd.
#
# /state/claude, /state/gemini, /state/copilot and /state/grok exist so that Docker gives a
# new named volume mounted there to this user; without the folder, the volume
# belongs to root.
RUN set -eu; \
    if ! grep -q '^adjutant:' /etc/group; then \
      ! awk -F: '$3 == 999 { found = 1 } END { exit !found }' /etc/group || { echo "GID 999 already taken" >&2; exit 1; }; \
      echo 'adjutant:x:999:' >> /etc/group; \
    fi; \
    if ! grep -q '^adjutant:' /etc/passwd; then \
      ! awk -F: '$3 == 999 { found = 1 } END { exit !found }' /etc/passwd || { echo "UID 999 already taken" >&2; exit 1; }; \
      echo 'adjutant:x:999:999:Adjutant runner:/var/lib/adjutant:/sbin/nologin' >> /etc/passwd; \
    fi; \
    if ! grep -q '^agent:' /etc/group; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/group || { echo "GID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:' >> /etc/group; \
    fi; \
    if ! grep -q '^agent:' /etc/passwd; then \
      ! awk -F: '$3 == 1000 { found = 1 } END { exit !found }' /etc/passwd || { echo "UID 1000 already taken" >&2; exit 1; }; \
      echo 'agent:x:1000:1000:Adjutant agent:/home/agent:/bin/bash' >> /etc/passwd; \
    fi; \
    mkdir -p /etc/adjutant /var/lib/adjutant /home/agent /state/claude /state/gemini /state/copilot /state/grok /workspace /opt/workfort/tools/bin; \
    chown 1000:1000 /home/agent /state /state/claude /state/gemini /state/copilot /state/grok /workspace /opt/workfort/tools /opt/workfort/tools/bin; \
    chmod 0755 /home/agent /state /workspace /etc/adjutant; \
    chown 999:999 /var/lib/adjutant; \
    chmod 0700 /state/claude /state/gemini /state/copilot /state/grok /var/lib/adjutant
# Each runtime has its own bootstrap; the supervisor points the runner at it.
COPY native/bootstrap.md /etc/adjutant/bootstrap-adjutant-native.md
COPY acp/bootstrap.md /etc/adjutant/bootstrap-adjutant-acp.md
RUN chmod 0644 /etc/adjutant/bootstrap-adjutant-native.md /etc/adjutant/bootstrap-adjutant-acp.md

# No way back to root for tools: remove sudo, su and newuidmap/newgidmap,
# clear every setuid/setgid bit and every file capability (design wi_b3fc4cb1
# section 8, amendment 3). check/image fails if any of them come back.
RUN set -eu; \
    rm -f /usr/bin/sudo /usr/sbin/sudo /usr/bin/su /usr/sbin/su /usr/bin/newuidmap /usr/bin/newgidmap /usr/sbin/newuidmap /usr/sbin/newgidmap; \
    find / -xdev -perm /6000 ! -type l -exec chmod ug-s {} +; \
    find / -xdev -type f -print0 | xargs -0 -r getcap | awk '{ print $1 }' | while read -r f; do setcap -r "$f"; done; \
    test -z "$(find / -xdev -perm /6000 ! -type l)"; \
    test -z "$(find / -xdev -type f -print0 | xargs -0 -r getcap)"

# The image starts as root (numeric USER 0: Nexus parseNumericUser accepts only
# a numeric UID[:GID]). catatonit is PID 1 as root; nothing secret goes in its
# environment or arguments. Worker VMs need allow_root (docs/deployment.md).
USER 0

WORKDIR /workspace
# ADJUTANT_RUNTIME picks the first runner (default adjutant-acp with
# ADJUTANT_ACP_MODE, else adjutant-native); a runner
# that sees a profile naming the other runtime hands over at once.
ENTRYPOINT ["/usr/local/bin/catatonit", "--", "/usr/libexec/adjutant/supervise"]
