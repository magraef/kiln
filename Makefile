.PHONY: build build-fn test test-integration vet fmt check

build: build-fn
	go build -o bin/kiln ./cmd/kiln
	go build -o bin/kilnd ./cmd/kilnd

build-fn:
	go build -o bin/kiln-fn-apply-feature ./cmd/kiln-fn/apply-feature
	go build -o bin/kiln-fn-pod-checksum ./cmd/kiln-fn/pod-checksum
	go build -o bin/kiln-fn-validate-features ./cmd/kiln-fn/validate-features

test:
	go test -race ./...

test-integration:
	go test -v -tags=integration -timeout=10m ./test/e2e/...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

check: fmt vet test build
