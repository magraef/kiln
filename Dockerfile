# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

COPY go.mod go.sum ./
RUN go mod download

COPY api/ ./api/
COPY cmd/kilnd/ ./cmd/kilnd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X github.com/magraef/kiln/internal/version.Version=${VERSION} -X github.com/magraef/kiln/internal/version.Commit=${COMMIT} -X github.com/magraef/kiln/internal/version.Date=${DATE}" \
    -o /out/kilnd ./cmd/kilnd

FROM gcr.io/distroless/static:nonroot
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
LABEL org.opencontainers.image.title="kilnd" \
      org.opencontainers.image.description="Lightweight, cacheless Kpt-native GitOps controller" \
      org.opencontainers.image.source="https://github.com/magraef/kiln" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.created="${DATE}"
USER 65532:65532
COPY --from=builder /out/kilnd /kilnd
ENTRYPOINT ["/kilnd"]
