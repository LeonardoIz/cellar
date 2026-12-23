# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
# The largest dependencies, compiled in a layer of their own that changes only with go.mod and go.sum.
RUN go mod download && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath modernc.org/sqlite \
    github.com/modelcontextprotocol/go-sdk/mcp github.com/coreos/go-oidc/v3/oidc github.com/tiktoken-go/tokenizer
COPY cmd ./cmd
COPY internal ./internal
COPY --from=web /src/internal/webui/build/dist ./internal/webui/build/dist
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/cellar ./cmd/cellar
# Empty 0700 mount points owned by the service user: Docker copies them into a new named volume, so a
# fresh /data, /backup or /bundles is writable by uid 1000 without root, capabilities or ct.
RUN mkdir -m 0700 /mounts /mounts/data /mounts/backup /mounts/bundles

FROM ghcr.io/leonardoiz/ct-base:0.6-scratch
COPY --from=build --chown=1000:1000 /mounts/ /
COPY --from=build /out/cellar /usr/bin/cellar
COPY deploy/ct/ /etc/ct/
COPY LICENSE THIRD_PARTY_NOTICES.txt /usr/share/doc/cellar/
ENV CELLAR_ADDR=:8080 CELLAR_ARTIFACT_ADDR=:8081 CELLAR_DATA_DIR=/data
RUN ["ct", "check"]
VOLUME /data
# 8081 serves artifacts only when CELLAR_ARTIFACT_PUBLIC_URL is set.
EXPOSE 8080 8081
