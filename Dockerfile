# === BUILD STAGE ===
FROM golang:1.25-alpine AS builder

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/notif-server"

# Install build dependencies
RUN apk add --no-cache git ca-certificates tzdata

ENV GOPRIVATE="github.com/Bastien-Antigravity/*" \
    GOWORK=off

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=fleet_token \
    set -eu; \
    if [ -s /run/secrets/fleet_token ]; then \
      export GIT_CONFIG_GLOBAL=/tmp/fleet.gitconfig; \
      TOKEN=$(tr -d '[:space:]' < /run/secrets/fleet_token); \
      git config --file "$GIT_CONFIG_GLOBAL" url."https://x-access-token:${TOKEN}@github.com/Bastien-Antigravity/".insteadOf "https://github.com/Bastien-Antigravity/"; \
    fi; \
    trap 'rm -f /tmp/fleet.gitconfig' EXIT; \
    retry() { n=0; until "$@"; do n=$((n + 1)); [ "$n" -ge 4 ] && return 1; echo "Download failed (attempt $n/4), retrying in $((n * 5))s..." >&2; sleep $((n * 5)); done; }; \
    retry go mod download && \
    go mod verify

COPY . .

RUN VERSION=$(tr -d '[:space:]' < VERSION.txt) && test -n "${VERSION}" && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X 'github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/version.BuildVersion=${VERSION}' -X 'github.com/Bastien-Antigravity/notif-server/src/core.ServerVersion=${VERSION}'" -o /notif-server-bin ./cmd/notif-server

# === RUNTIME STAGE ===
FROM alpine:3.20

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/notif-server"

# Install runtime dependencies
RUN apk add --no-cache ca-certificates tzdata

WORKDIR /notif-server

# Copy binary and VERSION.txt from build stage
COPY --from=builder /notif-server-bin /notif-server/notif-server
COPY --from=builder /src/VERSION.txt /notif-server/VERSION.txt

# Set the entrypoint
ENTRYPOINT ["/notif-server/notif-server"]
