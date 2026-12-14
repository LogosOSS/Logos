# The image an agent session runs in.
#
# It holds a coding agent, the tools it needs to do development work, and a
# browser for screenshots. It deliberately holds no credentials and no Docker
# client: everything privileged is done by the runner service outside this
# container (see app/docker_engine.py for the sandbox this image runs under).
# Resolve the same Maven toolchain and project dependencies as the application
# image while build-time network access is available. Running test-compile
# warms compiler/plugin dependencies that dependency:go-offline can miss.
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS workspace-control
WORKDIR /src
COPY logos-agent/worker/go.mod logos-agent/worker/go.sum ./
COPY logos-agent/worker/cmd/workspace ./cmd/workspace
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /workspace-control ./cmd/workspace

FROM maven:3-eclipse-temurin-27@sha256:6cf6dbf7adbc1b36134edad7a1f0f0b3c1b2426f0ad9d1816e8aced6cee814c8 AS java-verification
COPY logos-webservice/install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jdk && rm /tmp/install-temurin.sh
ENV JAVA_VERSION=jdk-25.0.5.1+2
WORKDIR /build/logos-webservice
COPY logos-webservice/pom.xml ./pom.xml
COPY logos-webservice/src ./src
# Same Central-to-mirror failover as the application image.
COPY logos-webservice/maven-central /opt/maven-central
ENV MAVEN_ARGS="-Daether.transport.http.retryHandler.count=2"
RUN /opt/maven-central/mvn.sh --batch-mode --no-transfer-progress \
      -Dmaven.repo.local=/opt/logos-verification/maven-repository test-compile
RUN --network=none rm -rf target \
  && mvn --offline --batch-mode --no-transfer-progress \
       -Dmaven.repo.local=/opt/logos-verification/maven-repository test-compile

# Keep the content-addressed npm cache so npm ci can validate each session's
# actual lockfile offline; changed dependency versions fail instead of using
# node_modules from a different revision.
FROM node:26-bookworm-slim@sha256:c54438ba7af5c051f986abcbd084d07111a0c442343f3c27941806a4dddcb57c AS ui-verification
WORKDIR /build/logos-ui
COPY logos-ui/package.json logos-ui/package-lock.json ./
RUN npm ci --cache /opt/logos-verification/npm-cache --no-audit --no-fund
COPY logos-ui/src ./src
COPY logos-ui/public ./public
COPY logos-ui/angular.json logos-ui/tsconfig.json logos-ui/tsconfig.app.json logos-ui/tsconfig.spec.json ./
COPY logos-ui/postcss.config.mjs logos-ui/vitest-base.config.mts ./
ENV CI=true NG_CLI_ANALYTICS=false LANG=C.UTF-8
RUN --network=none npm ci --offline --cache /opt/logos-verification/npm-cache --no-audit --no-fund \
  && node node_modules/@angular/cli/bin/ng.js build --configuration production \
  && node node_modules/@angular/cli/bin/ng.js test --watch=false

FROM node:26-bookworm-slim@sha256:c54438ba7af5c051f986abcbd084d07111a0c442343f3c27941806a4dddcb57c

ENV DEBIAN_FRONTEND=noninteractive \
    PYTHONUNBUFFERED=1 \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    # Playwright's browsers go somewhere the unprivileged user owns and the
    # read-only root filesystem still permits at build time.
    PLAYWRIGHT_BROWSERS_PATH=/opt/playwright

# System packages come from the current Debian archive without version pins:
# Debian drops superseded versions from its archive, so exact pins only resolve
# through snapshot.debian.org, and snapshot services failed builds for hours.
# The base image stays pinned by digest; apt verifies the archive's signatures.
RUN apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update \
  && apt-get install -y --no-install-recommends \
      git \
      openssh-client \
      ca-certificates \
      curl \
      gnupg \
      jq \
      ripgrep \
      python3 \
      python3-venv \
      python3-pip \
      # Chromium's runtime dependencies, installed here so that sessions need
      # no `playwright install-deps`.
      libnss3 libnspr4 libatk1.0-0 \
      libatk-bridge2.0-0 libcups2 libdrm2 \
      libxkbcommon0 libxcomposite1 libxdamage1 \
      libxfixes3 libxrandr2 libgbm1 \
      libpango-1.0-0 libcairo2 libasound2 \
  && rm -rf /var/lib/apt/lists/*

# A JDK, so a session can build and test logos-webservice. It targets Java 25
# (see logos-webservice/pom.xml), which Debian bookworm does not package at all,
# so it comes from Adoptium rather than from the distribution. The service's
# Maven distribution and offline repository come from the build stage below.
ARG JDK_VERSION=25
# The exact package version from Adoptium's repository (it keeps old releases).
ARG JDK_PACKAGE_VERSION=25.0.5.1.0+2-0
RUN curl --proto =https -fsSL https://packages.adoptium.net/artifactory/api/gpg/key/public \
      | gpg --dearmor -o /usr/share/keyrings/adoptium.gpg \
  && echo "deb [signed-by=/usr/share/keyrings/adoptium.gpg] https://packages.adoptium.net/artifactory/deb $(. /etc/os-release && echo "$VERSION_CODENAME") main" \
      > /etc/apt/sources.list.d/adoptium.list \
  && apt-get update \
  && apt-get install -y --no-install-recommends "temurin-${JDK_VERSION}-jdk=${JDK_PACKAGE_VERSION}" \
  && java -version 2>&1 | grep -F 'build 25.0.5.1+2' \
  && rm -rf /var/lib/apt/lists/*

# GitHub CLI, the release package of an exact version verified against its
# SHA-256. The official apt repository only serves the newest release, so a
# version pinned there stops resolving with the next gh release. Its only
# dependency, git, is installed above. Bump GH_VERSION and both hashes together
# (from the release's gh_<version>_checksums.txt).
ARG GH_VERSION=2.104.0
ARG GH_SHA256_AMD64=f90d578cbc4c3b067dfc4a1a540cef41faef64eebfb280b548ab32455977a21f
ARG GH_SHA256_ARM64=95b0632a7e1b12761248b7266825b0eab0853cefb84a1e272d905acb6e436f6c
RUN arch="$(dpkg --print-architecture)" \
  && case "$arch" in \
       amd64) sha256="$GH_SHA256_AMD64" ;; \
       arm64) sha256="$GH_SHA256_ARM64" ;; \
       *) echo "no pinned gh package for $arch" >&2; exit 1 ;; \
     esac \
  && curl --proto =https -fsSL -o /tmp/gh.deb \
       "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_${arch}.deb" \
  && echo "${sha256}  /tmp/gh.deb" | sha256sum -c - \
  && dpkg -i /tmp/gh.deb \
  && rm /tmp/gh.deb \
  && gh --version | grep -q "gh version ${GH_VERSION} "

# uv, matching the pin used by the other Logos images.
COPY --from=ghcr.io/astral-sh/uv:0.13.9 /uv /usr/local/bin/uv

# Logos targets Python 3.13; Debian bookworm ships 3.11. Install the interpreter
# at build time into a shared location, so a session runs `uv venv --python
# 3.13` instantly instead of downloading ~30 MB on every run — and so it works
# at all, since the session's root filesystem is read-only.
#
# 3.12 as well, and not as a spare: Athena's nbstripout hook pins
# `language_version: python3.12`, and without that interpreter its hook
# environment cannot be built at all.
ENV UV_PYTHON_INSTALL_DIR=/opt/uv-python
RUN uv python install 3.13.18 3.12.16 && chmod -R a+rX /opt/uv-python

# Dependabot updates the exact workspace CLI versions and their lockfile.
# Install Chromium with the same Playwright that the screenshot helper loads.
ENV PATH=/opt/logos-workspace-tools/node_modules/.bin:$PATH \
    NODE_PATH=/opt/logos-workspace-tools/node_modules \
    DISABLE_AUTOUPDATER=1
COPY logos-agent/workspace/package.json logos-agent/workspace/package-lock.json /opt/logos-workspace-tools/
# Do not run dependency lifecycle hooks automatically. Claude's locked
# wrapper explicitly links the native binary from its locked platform package.
RUN npm ci --prefix /opt/logos-workspace-tools --omit=dev --include=optional --ignore-scripts --no-audit --no-fund \
  && node /opt/logos-workspace-tools/node_modules/@anthropic-ai/claude-code/install.cjs \
  && npm cache clean --force \
  && playwright install chromium \
  && chmod -R a+rX /opt/playwright
# Fail the image build if npm omitted the native CLI or the locked browser is absent.
RUN --network=none claude --version \
  && playwright --version \
  && node -e 'const fs = require("node:fs"); fs.accessSync(require("playwright").chromium.executablePath(), fs.constants.X_OK)'

# The repository's own linters, installed at build time because a session has
# no network to install them with. Without this an agent cannot run what the
# house rules ask it to run: `pre-commit` fetches every hook from GitHub the
# first time, `pip install black` reaches PyPI, and the sandbox reaches
# neither. Sessions were pushing unformatted code and finding out from a red
# check nobody told them about.
#
# Logos' hooks are `language: system` and run the tools locked in
# tools/pre-commit/requirements.lock, all installed into this venv, so they
# need no hook environments; install-hooks still validates the copied config
# and prepares the store at PRE_COMMIT_STORE.
# A venv of its own at the shared location the other Logos images use, not
# a tool install under /root: the session runs as `agent`, and everything it
# needs has to be readable without opening up root's home. Deliberately no
# VIRTUAL_ENV — this venv holds the linters, and a session building the
# project makes its own; pointing uv at this one would only confuse it.
ENV PATH=/opt/venv/bin:$PATH \
    PRE_COMMIT_STORE=/opt/pre-commit
COPY .pre-commit-config.yaml /tmp/hooks/.pre-commit-config.yaml
COPY tools/pre-commit/requirements.lock /tmp/hooks/pre-commit.lock
RUN uv venv --python 3.13.18 /opt/venv \
  && uv pip install --python /opt/venv --no-deps --require-hashes -r /tmp/hooks/pre-commit.lock \
  && uv pip check --python /opt/venv \
  && cd /tmp/hooks \
  && git init -q . \
  && git config user.email agent@logos.invalid \
  && git config user.name agent \
  && PRE_COMMIT_HOME=/opt/pre-commit pre-commit install-hooks --config .pre-commit-config.yaml \
  && chmod -R a+rX /opt/pre-commit /opt/venv \
  && rm -rf /tmp/hooks

COPY --from=java-verification /usr/share/maven /usr/share/maven
COPY --from=java-verification /opt/logos-verification/maven-repository /opt/logos-verification/maven-repository
COPY --from=ui-verification /opt/logos-verification/npm-cache /opt/logos-verification/npm-cache
ENV PATH=/usr/share/maven/bin:$PATH
RUN chmod -R a+rX /usr/share/maven /opt/logos-verification

# Unprivileged user. The runner starts the container as `agent`; nothing in a
# session ever runs as root.
# /cache is the mount point of a linked repository's workspace cache. Docker
# fills an empty named volume from the image directory it is mounted over,
# ownership included, so a fresh cache volume belongs to the session user.
# The verifier mounts a separately reserved private scratch directory.
RUN useradd --create-home --shell /bin/bash --uid 10001 agent \
  && mkdir -p /workspace /artifacts /cache /logos-verifier-scratch \
  && chown -R agent:agent /workspace /artifacts /cache /home/agent

COPY --from=workspace-control /workspace-control /usr/local/bin/logos-agent-workspace
COPY --chown=agent:agent logos-agent/workspace/verify_checkout.py /usr/local/lib/verify_checkout.py
COPY --chown=agent:agent logos-agent/workspace/screenshot.js /usr/local/lib/screenshot.js
# `logos-github`: how a session of a linked repository asks the runner to
# read or comment on GitHub, since the session holds no credential.
RUN ln -s /usr/local/bin/logos-agent-workspace /usr/local/bin/logos-github

USER agent
WORKDIR /workspace

# HOME lives on the workspace volume because the root filesystem is
# read-only. The harness replaces it at the start of every session — a
# previous session is untrusted, and a credential-bearing session must not
# read the hooks, dotfiles, or poisoned caches it left — so nothing stored
# here is meant to survive a session.
#
# pre-commit's store goes with it, because a store is not read-only: it
# takes a lock file and writes to its little sqlite database on every run,
# and the seeded one at /opt/pre-commit is on the read-only root filesystem.
# The harness gives each session a store of its own holding a copy of the
# seeded database, whose rows point back at the hook environments in /opt —
# reading those is all pre-commit does with them once they are installed.
ENV HOME=/workspace/.home \
    PRE_COMMIT_HOME=/workspace/.home/pre-commit

ENTRYPOINT ["/usr/local/bin/logos-agent-workspace"]
