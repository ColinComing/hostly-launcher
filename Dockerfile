# Hostly Deploys only needs a Dockerfile for anything outside its
# natively detected frameworks (HTML/React/Next.js/PHP/Node.js/Django).
# Build the tiny Go gateway, then run it in a slim image. The core
# binary is NOT baked in: the gateway downloads it at first start
# from CORE_URL (set in the Hostly console) and verifies its sha256.
FROM golang:1.22-bookworm AS build
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /out/gateway .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=build /out/gateway ./gateway
# Geo data files are NOT copied from the repo (they are large binaries):
# the gateway downloads them at first start, sha256-pinned.
RUN chown -R nobody:nogroup /app
USER nobody
CMD ["./gateway"]
