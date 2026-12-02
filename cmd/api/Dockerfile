# Hosted API image. Build context is the repo root:
#   docker build -f cmd/api/Dockerfile --build-arg VERSION=<tag> .

ARG ALPINE_IMAGE=alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

# The builder runs on the build platform and cross-compiles (CGO is off), so a
# multi-platform build never compiles Go under QEMU.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine3.23@sha256:f70850ef6ce341e8b6427f677049145d63c0b7ce002d4d7e3d464828b1b96dcd AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0-dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/api/ ./cmd/api/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -ldflags="-X main.version=${VERSION}" -o /api ./cmd/api

FROM ${ALPINE_IMAGE}
RUN apk add --no-cache dumb-init \
    && addgroup -g 1000 api && adduser -u 1000 -G api -s /bin/sh -D api
USER api
COPY --from=builder /api /usr/local/bin/api
ENV API_PORT=3005
EXPOSE 3005
CMD ["dumb-init", "api"]
