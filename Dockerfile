# syntax=docker/dockerfile:1.7

# Stage 1: Build Mattermost Webapp (Team Edition, no enterprise) on $BUILDPLATFORM
FROM --platform=$BUILDPLATFORM node:24.11.1-bookworm-slim AS webapp-builder
WORKDIR /src/webapp

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates python3 make g++ \
    && rm -rf /var/lib/apt/lists/* \
    && git config --global url."https://github.com/".insteadOf "ssh://git@github.com/"

COPY webapp/ ./
RUN npm ci --no-audit --no-fund \
    && NODE_OPTIONS="--max-old-space-size=4096" npm run build --workspace channels

# Stage 2: Cross-compile Mattermost Server (Team Edition, AGPLv3) on $BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS server-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src/server

ENV GOTOOLCHAIN=auto
COPY server/ ./
COPY docker/entrypoint.sh /tmp/entrypoint.sh

RUN go work init \
    && go work use . \
    && go work use ./public \
    && mkdir -p /rootfs/mattermost/bin /rootfs/mattermost/config /rootfs/mattermost/logs \
        /rootfs/mattermost/plugins /rootfs/mattermost/client/plugins /rootfs/mattermost/data \
    && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
        -tags production \
        -trimpath \
        -ldflags="-s -w" \
        -o /rootfs/mattermost/bin/mattermost \
        ./cmd/mattermost \
    && cp -r i18n templates fonts /rootfs/mattermost/ \
    && cp /tmp/entrypoint.sh /rootfs/mattermost/entrypoint.sh \
    && chmod 0755 /rootfs/mattermost/entrypoint.sh

# Stage 3: Minimal non-root runtime (UID/GID 1000:1000, read-only rootfs ready)
# Zero RUN instructions so cross-arch builds work without QEMU emulation.
FROM alpine:3.21 AS runtime

COPY --from=server-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=server-builder --chown=1000:1000 /rootfs/mattermost /mattermost
COPY --from=webapp-builder --chown=1000:1000 /src/webapp/channels/dist /mattermost/client

ENV PATH="/mattermost/bin:${PATH}" \
    SSL_CERT_FILE="/etc/ssl/certs/ca-certificates.crt" \
    PGSSLROOTCERT="/etc/ssl/certs/ca-certificates.crt" \
    MM_CONFIG="/mattermost/config/config.json"

USER 1000:1000
WORKDIR /mattermost
EXPOSE 8065

ENTRYPOINT ["/mattermost/entrypoint.sh"]
CMD ["mattermost"]
