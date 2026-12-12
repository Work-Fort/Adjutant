# SPDX-License-Identifier: Apache-2.0

# Adjutant minimal Bash-first ACP runner image.
# Proprietary ACP binaries (such as agy) are mounted read-only at runtime or
# layered into a private derived image rather than baked into the public image.

ARG SHARKFIN_IMAGE=ghcr.io/work-fort/sharkfin:v0.42.2
ARG HIVE_IMAGE=ghcr.io/work-fort/hive:v0.11.2

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod ./
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/adjutant-acp ./cmd/adjutant-acp

FROM ${SHARKFIN_IMAGE} AS sharkfin
FROM ${HIVE_IMAGE} AS hive

FROM node:22-bookworm-slim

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
ENV DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent

RUN curl -fsSL https://mise.run | MISE_INSTALL_PATH=/usr/local/bin/mise sh
ENV ADJUTANT_TOOLS_DIR=/opt/workfort/tools
ENV MISE_TRUSTED_CONFIG_PATHS=/workspace
ENV PATH=/opt/workfort/tools/bin:/root/.local/share/mise/shims:/usr/local/bin:/usr/bin:/bin

COPY --from=build    /out/adjutant-acp        /usr/local/bin/adjutant-acp
COPY --from=sharkfin /usr/local/bin/sharkfin   /usr/local/bin/sharkfin
COPY --from=hive     /usr/local/bin/hive       /usr/local/bin/hive
RUN chmod 755 /usr/local/bin/adjutant-acp /usr/local/bin/sharkfin /usr/local/bin/hive

RUN mkdir -p /etc/adjutant /state /workspace /opt/workfort/tools/bin
COPY bootstrap.md /etc/adjutant/bootstrap.md

WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/adjutant-acp"]
