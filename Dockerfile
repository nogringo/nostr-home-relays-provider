# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o provider ./cmd/provider

FROM alpine:latest

# ca-certificates: the provider connects to wss:// relays
RUN apk add --no-cache ca-certificates && addgroup -S provider && adduser -S provider -G provider

WORKDIR /app

COPY --from=builder /app/provider /app/provider

RUN mkdir -p /app/data && chown -R provider:provider /app/data

EXPOSE 3335

USER provider

VOLUME ["/app/data"]

# Assumes the default PROVIDER_ADDR.
HEALTHCHECK --interval=1m --timeout=10s CMD wget -q -O /dev/null http://127.0.0.1:3335/healthz || exit 1

ENTRYPOINT ["/app/provider"]
