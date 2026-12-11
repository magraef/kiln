VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/magraef/kiln/internal/version.Version=$(VERSION) \
	-X github.com/magraef/kiln/internal/version.Commit=$(COMMIT) \
	-X github.com/magraef/kiln/internal/version.Date=$(DATE)

.PHONY: build build-fn templ ui-dev ui-preview test test-integration vet fmt check

templ:
	templ generate -path ./internal/ui/components

ui-dev:
	templ generate -path ./internal/ui/components --watch

ui-preview:
	KILN_UI_PREVIEW=127.0.0.1:8082 go test -v ./internal/ui -run TestUI_DevPreview

build: build-fn
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kiln ./cmd/kiln
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kilnd ./cmd/kilnd

build-fn:
	go build -trimpath -ldflags "-s -w" -o bin/kiln-fn-apply-feature ./cmd/kiln-fn/apply-feature
	go build -trimpath -ldflags "-s -w" -o bin/kiln-fn-pod-checksum ./cmd/kiln-fn/pod-checksum
	go build -trimpath -ldflags "-s -w" -o bin/kiln-fn-validate-features ./cmd/kiln-fn/validate-features

test:
	go test -race ./...

test-integration:
	go test -v -tags=integration -timeout=10m ./test/e2e/...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

check: fmt vet test build
