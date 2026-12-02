.PHONY: build test vet fmt check

build:
	go build -o bin/kiln ./cmd/kiln
	go build -o bin/kilnd ./cmd/kilnd

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

check: fmt vet test build
