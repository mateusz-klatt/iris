# One runtime for the prebuilt release and source-built deployment targets.

# Distroless has no shell, so /data is made here and its owner set on the copy below.
# This stage runs on the build host, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM busybox:1.38@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5 AS data
RUN mkdir /data

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS runtime
COPY --from=data --chown=65532:65532 /data /data
# Keep SQLite temporary files writable on both runtime paths.
ENV TMPDIR=/data
USER 65532:65532
VOLUME ["/data"]
EXPOSE 7878
# After a brief preflight port check, migrations and startup expiry run before iris serve binds
# 127.0.0.1:7878 to serve; once listening, GET /v1/status answers 200 {"status":"ok"} without a
# token or DB query, including during the 120s recovery window. 150s covers startup migrations
# and that window. Non-default --listen or TLS setups must override HEALTHCHECK CMD with a
# matching --url.
HEALTHCHECK --interval=30s --timeout=5s --start-period=150s --retries=3 \
  CMD ["/iris", "healthcheck", "--url", "http://127.0.0.1:7878/v1/status"]
ENTRYPOINT ["/iris"]
# D1 requires TLS flags before listening beyond loopback.
CMD ["serve", "--db", "/data/iris.db", "--token-file", "/data/hub.token"]

# make image selects deploy; unused source-build stages are pruned for releases.
FROM node:26-bookworm-slim@sha256:91800df00693b328158b9ed5ed77eb28d63afdba500fed37789eed57dc17e214 AS console
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci --ignore-scripts
COPY web/ ./
RUN npm run build

FROM golang:1.27.5-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e AS binary
ARG VERSION=dev
ARG COMMIT
ARG MODIFIED
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=console /src/web/dist/ ./internal/webui/dist/
# Use make image to pass the source checkout's identity; .git is intentionally not copied.
RUN test -n "$COMMIT" && test -n "$MODIFIED" && CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w -X github.com/mateusz-klatt/iris/internal/buildinfo.Version=$VERSION -X github.com/mateusz-klatt/iris/internal/buildinfo.Commit=$COMMIT -X github.com/mateusz-klatt/iris/internal/buildinfo.Modified=$MODIFIED" -o /out/iris ./cmd/iris

FROM runtime AS deploy
COPY --from=binary /out/iris /iris

# GoReleaser and release.yml supply pure-Go binaries in platform-named directories.
# Keep release last so GoReleaser snapshots use it without extra build flags.
FROM runtime AS release
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/iris /iris
