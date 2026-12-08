# Build
FROM golang:1.26-alpine AS build

WORKDIR /src

# Dependencies first so a code-only change reuses the module layer.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# The release tag, shown on the console's status page; a build without one
# falls back to the commit, or "dev".
ARG VERSION=""

# Static binary: the runtime stage has no libc.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/server ./cmd/server

# Fictitious usage for the demo (demo/compose.yaml). Its own stage, so the
# release image never carries a binary that writes fake rows.
FROM build AS seed-build
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/seed ./cmd/seed

FROM alpine:3.20 AS seed
COPY --from=seed-build /out/seed /app/seed
COPY pricing.toml /app/pricing.toml
WORKDIR /app
ENTRYPOINT ["/app/seed"]

# Runtime (the default target: keep it last)
FROM alpine:3.20

# ca-certificates is required: the relay makes outbound TLS calls to the AI
# providers. Without it every upstream request fails certificate verification.
RUN apk add --no-cache ca-certificates \
    && adduser -D -u 10001 app

WORKDIR /app

COPY --from=build /out/server /app/server
# The pricing table is read at startup from PRICING_PATH (default: pricing.toml,
# resolved relative to WORKDIR). Ship it in the image so the service is
# self-contained; mount over it to change prices without a rebuild.
COPY pricing.toml /app/pricing.toml

USER app

EXPOSE 8080

ENTRYPOINT ["/app/server"]
