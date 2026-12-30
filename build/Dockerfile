# SPDX-License-Identifier: Apache-2.0

# ghcr.io/work-fort/adjutant-build: the image Adjutant's test jobs run in (Nexus
# build jobs on the Fargate pool, which only runs public ghcr.io/work-fort/
# images). It holds the toolchain and a warm module cache, never the code under
# test (the job checks the repository out) and never a secret.
#
# Build from the repository root:
#   docker build -f build/Dockerfile -t adjutant-build:local .

FROM registry.fedoraproject.org/fedora-minimal:45

# gcc and glibc-devel: `go test -race` needs cgo. nodejs/npm, python3, file,
# tar, xz, jq: tools-updater's offline tests. sudo: the root tests.
# android-tools: the real adb for the device tests.
RUN microdnf install -y --nodocs --setopt=install_weak_deps=0 \
      android-tools \
      bash \
      ca-certificates \
      coreutils \
      curl \
      diffutils \
      file \
      findutils \
      gawk \
      gcc \
      git \
      glibc-devel \
      grep \
      gzip \
      jq \
      nodejs \
      nodejs-npm \
      procps-ng \
      python3 \
      sed \
      ShellCheck \
      shadow-utils \
      sudo \
      tar \
      unzip \
      which \
      xz \
    && microdnf clean all \
    && rm -rf /var/cache/dnf /var/cache/yum

# mise, with its data in /opt/mise so that `mise run` in a checkout finds the
# Go it pins already installed for every user.
ENV MISE_DATA_DIR=/opt/mise \
    MISE_CACHE_DIR=/tmp/mise-cache
RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh

# Go from mise.toml (the single place the version is pinned), linked to
# /usr/local/go so plain `go` works without mise as well.
COPY mise.toml /etc/mise/config.toml
RUN mise trust /etc/mise/config.toml \
    && mise install \
    && ln -s "$(mise where go)" /usr/local/go \
    && /usr/local/go/bin/go version \
    && chmod -R a+rX /opt/mise

# A non-root user with passwordless sudo for the root tests (TestDropAllThreads,
# TestToolUserCannotTouchBackup). UID 1001, so it does not collide with the
# UIDs those tests use (1000 tool user, 999 runner).
RUN useradd --uid 1001 --user-group --create-home --shell /bin/bash builder \
    && echo 'builder ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/builder \
    && chmod 0440 /etc/sudoers.d/builder \
    && git config --system safe.directory '*'

ENV GOPATH=/opt/go \
    GOMODCACHE=/opt/go/pkg/mod \
    GOTOOLCHAIN=local \
    CGO_ENABLED=1 \
    PATH=/usr/local/go/bin:/opt/go/bin:/usr/local/bin:/usr/bin:/bin

# Warm the module cache from both modules. Only go.mod/go.sum are copied, so
# the cache layer changes only when the dependencies do.
COPY native/go.mod native/go.sum /tmp/mods/native/
COPY acp/go.mod acp/go.sum /tmp/mods/acp/
RUN mkdir -p /opt/go \
    && (cd /tmp/mods/native && go mod download) \
    && (cd /tmp/mods/acp && go mod download) \
    && rm -rf /tmp/mods /tmp/mise-cache \
    && chown -R builder:builder /opt/go /opt/mise

ARG ADJUTANT_BUILD_SOURCE=https://github.com/Work-Fort/Adjutant
LABEL org.opencontainers.image.source="${ADJUTANT_BUILD_SOURCE}" \
      org.opencontainers.image.description="Build and test image for Adjutant's Nexus test jobs" \
      org.opencontainers.image.licenses="Apache-2.0"

USER builder
WORKDIR /home/builder
ENV HOME=/home/builder \
    MISE_TRUSTED_CONFIG_PATHS=/
CMD ["bash"]
