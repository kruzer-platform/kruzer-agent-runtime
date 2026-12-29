# The sandbox: where one execution of an agent runs (docs/sandbox-contract.md). Built from the
# root of the repo: docker build -f sandbox/Dockerfile .
#
# Each architecture is built on its own kind of machine: warming the caches compiles a lot, and
# emulated it would take very long. No secrets at build time or in the image.
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS adapter
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/sandbox cmd/sandbox
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/kruzer-sandbox ./cmd/sandbox

# What is not in the base image: pinned by version, checked by hash.
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS tools
ARG TARGETARCH
# Claude Code is one binary. Its npm package only chooses the platform's, so this is that one,
# without Node. The hashes are npm's (npm view @anthropic-ai/claude-code-linux-x64@<version> dist.integrity).
ENV CLAUDE_CODE_VERSION=2.1.352 \
    CLAUDE_CODE_SHA512_amd64=vQxyky4iTGbBPk9U8I4LGM7TR7M2pqfxhuMtGp5naZCjBB6nPeCOs61EgMmPrcGwq89/Q9EjNnOV9U1rCVWzBQ== \
    CLAUDE_CODE_SHA512_arm64=O81z5EDWzCrJ6dHF53qDSODrD3Y2wnX2LkNanvryS9e3kkXXYQHiX4kdUQEgDz5ajDT/+sL1XZSpiw7nBIt7EQ== \
    GH_VERSION=2.108.0 \
    GH_SHA256_amd64=09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e \
    GH_SHA256_arm64=46bb1b078dc84ce817b6a14dc1eeb3e1d7c7e6c16f61a84b73ed8a2f4466df02
WORKDIR /tmp/tools
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
RUN case "$TARGETARCH" in amd64) npm=x64 ;; arm64) npm=arm64 ;; *) echo "no $TARGETARCH" >&2; exit 1 ;; esac; \
    want="CLAUDE_CODE_SHA512_$TARGETARCH"; \
    curl -sSfLo claude.tgz "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-$npm/-/claude-code-linux-$npm-$CLAUDE_CODE_VERSION.tgz"; \
    echo "$(base64 -d <<<"${!want}" | od -An -vtx1 | tr -d ' \n')  claude.tgz" | sha512sum -c -; \
    tar -xzf claude.tgz package/claude; \
    install -D -m 0755 package/claude /out/claude
RUN want="GH_SHA256_$TARGETARCH"; \
    curl -sSfLo gh.tgz "https://github.com/cli/cli/releases/download/v$GH_VERSION/gh_${GH_VERSION}_linux_$TARGETARCH.tar.gz"; \
    echo "${!want}  gh.tgz" | sha256sum -c -; \
    tar -xzf gh.tgz --strip-components=2 "gh_${GH_VERSION}_linux_$TARGETARCH/bin/gh"; \
    install -D -m 0755 gh /out/gh

# The base image already has git, make and gcc (for the race detector).
FROM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS base
RUN groupadd --gid 65532 agent \
    && useradd --uid 65532 --gid 65532 --create-home --home-dir /home/agent --shell /bin/bash agent \
    && install -d -o agent -g agent /work \
    && find / -xdev -type f -perm /6000 -exec chmod a-s {} +
# The folder the agent can write goes last in the PATH. GOTOOLCHAIN=auto: a service may ask for a newer Go than this one, and the proxy has it.
ENV HOME=/home/agent GOPATH=/home/agent/go GOTOOLCHAIN=auto \
    PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/home/agent/go/bin

# The caches of an agent's first `make verify` (kruzer-platform, phase 2 plan, A8). Go finds
# things in them by path too, so they are filled at the paths the agent will use. At runtime
# HOME is an empty volume: the entrypoint links them there (internal/sandbox/caches.go).
FROM base AS caches
# The version, and the way to run it, of the template's Makefile.
ENV GOLANGCI_LINT_VERSION=v2.15.0
WORKDIR /work/warm
COPY sandbox/warm .golangci.yml ./
RUN go vet ./...
RUN go run "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$GOLANGCI_LINT_VERSION" run ./...
RUN go test -race ./...
# The modules are already extracted: their zips are not needed again.
RUN find "$HOME/go/pkg/mod/cache/download" -name '*.zip' -delete \
    && mkdir /caches \
    && mv "$HOME/go/pkg/mod" /caches/mod \
    && mv "$HOME/.cache/go-build" /caches/build \
    && mv "$HOME/.cache/golangci-lint" /caches/golangci-lint \
    && chmod -R a+rX /caches

FROM base
COPY --from=caches /caches /opt/kruzer/caches
COPY --from=tools /out/ /usr/local/bin/
COPY sandbox/primer.md /opt/kruzer/primer.md
COPY --from=adapter /out/kruzer-sandbox /usr/local/bin/kruzer-sandbox
# At runtime the root filesystem is read-only, with volumes at /work, /home/agent and /tmp.
USER 65532:65532
WORKDIR /work
ENTRYPOINT ["/usr/local/bin/kruzer-sandbox"]
