# === BUILD STAGE ===
FROM golang:1.25-alpine AS builder

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/notif-server"

# Install build dependencies
RUN apk add --no-cache git gcc musl-dev ca-certificates tzdata

WORKDIR /workspace

# Clone shared library modules for go.work resolution in builder stage
ARG FLEET_SYNC_SHA=develop
RUN git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/microservice-toolbox.git /workspace/microservice-toolbox && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/distributed-config.git /workspace/distributed-config && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/safe-socket.git /workspace/safe-socket && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/universal-logger.git /workspace/universal-logger && \
    git clone --depth 1 -b develop https://github.com/Bastien-Antigravity/flexible-logger.git /workspace/flexible-logger

# Copy notif-server source
WORKDIR /workspace/notif-server
COPY . .

# Initialize workspace go.work for cloned sibling modules and build binary
RUN cd /workspace && \
    go work init ./notif-server ./microservice-toolbox ./distributed-config ./safe-socket ./universal-logger ./flexible-logger && \
    cd /workspace/notif-server && \
    VERSION=$(cat VERSION.txt) && \
    CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X 'github.com/Bastien-Antigravity/microservice-toolbox/go/pkg/version.BuildVersion=${VERSION}' -X 'github.com/Bastien-Antigravity/notif-server/src/core.ServerVersion=${VERSION}'" -o /notif-server-bin ./cmd/notif-server

# === RUNTIME STAGE ===
FROM alpine:3.20

LABEL org.opencontainers.image.source="https://github.com/Bastien-Antigravity/notif-server"

# Install runtime dependencies
RUN apk add --no-cache ca-certificates tzdata

WORKDIR /notif-server

# Copy binary and VERSION.txt from build stage
COPY --from=builder /notif-server-bin /notif-server/notif-server
COPY --from=builder /workspace/notif-server/VERSION.txt /notif-server/VERSION.txt

# Set the entrypoint
ENTRYPOINT ["/notif-server/notif-server"]

