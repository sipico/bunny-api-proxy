# Build stage
FROM golang:1.27.5-alpine AS builder

# Install build dependencies
RUN apk add --no-cache git

WORKDIR /app

# Copy go mod files
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

# Copy source code
COPY . .

# The version in the startup log. The build context has no .git, so Go cannot
# find it: docker build --build-arg VERSION="$(git rev-parse --short HEAD)" .
ARG VERSION=dev

# Build the binary (CGO disabled - using pure Go SQLite driver)
RUN CGO_ENABLED=0 GOOS=linux go build -a -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
	-o bunny-api-proxy ./cmd/bunny-api-proxy

# An empty directory for the database
RUN mkdir /data

# Final stage - distroless for minimal attack surface
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /app

# Copy binary from builder
COPY --from=builder /app/bunny-api-proxy .

# A new Docker volume takes over the owner and mode of the directory it is
# mounted on. Without this one it belongs to root, and the proxy cannot start.
COPY --from=builder --chown=65532:65532 --chmod=700 /data /data

# Expose port
EXPOSE 8080

# Health check using built-in health subcommand (no shell/wget needed).
# It reads LISTEN_ADDR for the port (default: 8080) and always connects to localhost.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/app/bunny-api-proxy", "health"]

# Run as nonroot user (UID 65532, already default in :nonroot variant)
USER nonroot:nonroot

# Run the binary (exec form required - no shell available)
ENTRYPOINT ["/app/bunny-api-proxy"]
