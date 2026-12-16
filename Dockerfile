# syntax=docker/dockerfile:1.7

# Stage 1: Build Mattermost Webapp (Team Edition, no enterprise)
FROM node:24.11.1-bookworm-slim AS webapp-builder
WORKDIR /src/webapp

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates python3 make g++ \
    && rm -rf /var/lib/apt/lists/* \
    && git config --global url."https://github.com/".insteadOf "ssh://git@github.com/"

COPY webapp/ ./
RUN npm ci --no-audit --no-fund \
    && NODE_OPTIONS="--max-old-space-size=4096" npm run build --workspace channels

# Stage 2: Build Mattermost Server (Team Edition, AGPLv3, no enterprise)
FROM golang:1.25-bookworm AS server-builder
WORKDIR /src/server

ENV GOTOOLCHAIN=auto
COPY server/ ./
RUN go work init \
    && go work use . \
    && go work use ./public \
    && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
        -tags production \
        -trimpath \
        -ldflags="-s -w" \
        -o /out/mattermost \
        ./cmd/mattermost

# Stage 3: Minimal non-root runtime (UID/GID 1000:1000, read-only rootfs ready)
FROM debian:bookworm-slim AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 mattermost \
    && useradd --uid 1000 --gid 1000 --home-dir /mattermost --shell /usr/sbin/nologin --create-home mattermost \
    && mkdir -p /mattermost/bin /mattermost/client /mattermost/config /mattermost/logs /mattermost/plugins /mattermost/client/plugins /mattermost/data \
    && chown -R 1000:1000 /mattermost

COPY --from=server-builder --chown=1000:1000 /out/mattermost /mattermost/bin/mattermost
COPY --from=server-builder --chown=1000:1000 /src/server/i18n /mattermost/i18n
COPY --from=server-builder --chown=1000:1000 /src/server/templates /mattermost/templates
COPY --from=server-builder --chown=1000:1000 /src/server/fonts /mattermost/fonts
COPY --from=webapp-builder --chown=1000:1000 /src/webapp/channels/dist /mattermost/client
COPY --chown=1000:1000 docker/entrypoint.sh /mattermost/entrypoint.sh
RUN chmod 0755 /mattermost/entrypoint.sh

ENV PATH="/mattermost/bin:${PATH}" \
    PGSSLROOTCERT="/etc/ssl/certs/ca-certificates.crt" \
    MM_CONFIG="/mattermost/config/config.json"

USER 1000:1000
WORKDIR /mattermost
EXPOSE 8065

ENTRYPOINT ["/mattermost/entrypoint.sh"]
CMD ["mattermost"]
