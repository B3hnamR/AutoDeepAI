# syntax=docker/dockerfile:1
FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
COPY . .

# Pass --build-arg VERSION=1.0.0 (or git tag) so update checks compare against semver releases.
ARG VERSION=1.0.0
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/autodeepai ./cmd/autodeepai

FROM alpine:3.20

# hadolint ignore=DL3018
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -u 10001 app \
    && mkdir -p /data \
    && chown 10001:10001 /data

COPY --from=build /out/autodeepai /usr/local/bin/autodeepai

WORKDIR /app
USER 10001:10001

ENV AUTODEEP_HOST=0.0.0.0 \
    AUTODEEP_PORT=10087 \
    AUTODEEP_DATA_PATH=/data/autodeepai-data.json

VOLUME ["/data"]
EXPOSE 10087

ENTRYPOINT ["autodeepai"]
