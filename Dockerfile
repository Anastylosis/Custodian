# syntax=docker/dockerfile:1.7

# GO_VERSION mirrors the `go` directive in go.mod; CI checks the two agree.
ARG GO_VERSION=1.26.12

FROM golang:${GO_VERSION}-alpine AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
    -o /custodian ./cmd/custodian/

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /custodian /usr/local/bin/custodian
# The publish workflow generates the second file; a build without it passes too.
COPY LICENSE THIRD_PARTY_LICENSES.tx[t] /usr/share/doc/custodian/
# Config in /config/custodian/config.yaml, ledger and backups in
# /data/custodian/; mount both to keep them between runs.
ENV XDG_CONFIG_HOME=/config XDG_DATA_HOME=/data
WORKDIR /data
ENTRYPOINT ["custodian"]
