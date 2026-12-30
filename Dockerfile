# syntax=docker/dockerfile:1.7
# Multi-arch without emulation: Go cross-compiles on the build platform, and the final
# image only copies static binaries. No secrets at build time or in the image.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/server ./cmd/server

# The filter for secrets, of the version that the tests use. Go checks it against its checksum
# database. A cross-compiled binary goes to a folder of its own: hence the find.
FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS gitleaks
ARG TARGETOS TARGETARCH
COPY internal/secrets/gitleaks.version /
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go install -trimpath -ldflags "-s -w" "github.com/zricethezav/gitleaks/v8@$(cat /gitleaks.version)" \
    && mkdir /out && find /go/bin -name gitleaks -exec mv {} /out/ \;

# The runtime applies patches with git, under a shell's limits. This official image has both and
# the CAs, for both architectures, so nothing runs here. Non-root (uid 65532).
FROM buildpack-deps:bookworm-scm@sha256:f72a59dae9cb6862c944362ab93ec2d99cda8d2b8dbbabfb4b0b8a2ae832ebae
COPY --from=gitleaks /out/gitleaks /usr/local/bin/gitleaks
COPY --from=build /out/server /server
USER 65532:65532
EXPOSE 8080 8081
ENTRYPOINT ["/server"]
