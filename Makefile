.PHONY: build test test-integration vet fmt check

build:
	go build -o bin/kiln ./cmd/kiln
	go build -o bin/kilnd ./cmd/kilnd

test:
	go test -race ./...

test-integration:
	go test -v -tags=integration -timeout=10m ./test/e2e/...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

check: fmt vet test build
