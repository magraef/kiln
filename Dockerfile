# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY api/ ./api/
COPY cmd/kilnd/ ./cmd/kilnd/
COPY internal/ ./internal/

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/kilnd ./cmd/kilnd

FROM gcr.io/distroless/static:nonroot
USER 65532:65532
COPY --from=builder /out/kilnd /kilnd
ENTRYPOINT ["/kilnd"]
