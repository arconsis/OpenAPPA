# The gated kagent 1.0 agent image: kagent's own Go runtime image with
# its /app replaced by the same runtime plus AppaPluginKagent. The gate
# is on while APPA_ENABLED is true; without it the image serves the
# stock runtime.
#
# The kagent image below must be the version go.mod pins and the cluster
# runs.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/appa-kagent-adk-go

# ghcr.io/kagent-dev/kagent/golang-adk:1.0.1
FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:d3b1151d39c529a6f921a58a995ff699963012001d2e5075f69bf613abebc24d
COPY --from=build /out/app /app
COPY licenses /licenses
LABEL org.opencontainers.image.source=https://github.com/arconsis/OpenAPPA \
      org.opencontainers.image.title=appa-kagent-adk-go \
      org.opencontainers.image.description="kagent 1.0.1 Go agent runtime with the OpenAPPA policy plugin" \
      org.opencontainers.image.licenses="MIT AND Apache-2.0"
