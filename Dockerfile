# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:454d0b047f8c94058fee4e5c4c05c6ff84eb61989321c334cbb6f343f295a9eb AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
# npm ci alone, with no install fallback: falling back would resolve fresh
# versions of everything and ship an image built from dependencies no test
# ever ran against.
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS build
WORKDIR /src
# Dependencies change far less often than source, so resolve them in their own
# layer and keep the module cache warm across builds.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
# Only what the binary is built from, so a change to scripts, compose files,
# or the frontend source does not invalidate this layer.
COPY api ./api
COPY cmd ./cmd
COPY docs ./docs
COPY internal ./internal
COPY --from=web /src/internal/web/static/dist ./internal/web/static/dist

ARG TARGETOS TARGETARCH VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags "-s -w -X github.com/MysticRyuujin/upkeepd/internal/api.Version=${VERSION}" \
      -o /out/upkeepd ./cmd/upkeepd

# An empty data directory owned by the runtime user. Docker seeds a fresh
# named volume from whatever the image has at the mount point, ownership
# included. Without this the volume is created root-owned, the non-root
# process cannot write its instance key, and the container crash-loops on
# first start.
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/upkeepd /usr/local/bin/upkeepd
# 65532 is the nonroot user in the distroless images. Named rather than
# symbolic because the final stage has no shell to resolve a user name.
COPY --from=build --chown=65532:65532 /out/data /data
# Time zones come from the base image's /usr/share/zoneinfo. Do not point
# ZONEINFO at Go's own zip: tzdbVersion reads the version file beside the
# system database, so the recorded release would describe other rules.

USER nonroot:nonroot
EXPOSE 8080
VOLUME /data
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/upkeepd", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/upkeepd"]
CMD ["serve"]
