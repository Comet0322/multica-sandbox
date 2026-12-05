# Build from gateway/:
#   docker build -t multica-sandbox-gateway:<tag> gateway
ARG GO_IMAGE=golang:1.27.4-alpine

FROM ${GO_IMAGE} AS builder
WORKDIR /src/gateway
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /out/sandbox-gateway ./cmd/sandbox-gateway

FROM alpine:3.21
RUN apk add --no-cache ca-certificates \
	&& adduser -D -u 65532 gateway
COPY --from=builder /out/sandbox-gateway /usr/local/bin/sandbox-gateway
USER gateway
ENV GATEWAY_LISTEN=:8080
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
	CMD wget -q -O /dev/null "http://127.0.0.1${GATEWAY_LISTEN}/healthz" || exit 1
ENTRYPOINT ["/usr/local/bin/sandbox-gateway"]
