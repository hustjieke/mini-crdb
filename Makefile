VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GITCOMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -X main.Version=$(VERSION) -X main.GitCommit=$(GITCOMMIT)

.PHONY: build test race lint check-deps clean

build:
	go build -ldflags "$(LDFLAGS)" -o mini-crdb ./cmd/mini-crdb

test:
	go test ./...

race:
	go test -race ./...

lint:
	go vet ./...
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed, skipping"; \
	fi

check-deps:
	@if go list -deps ./cmd/mini-crdb | grep -q cockroachdb/pebble; then \
		echo "ERROR: cockroachdb/pebble must not be a dependency of mini-crdb"; \
		exit 1; \
	fi

clean:
	rm -f mini-crdb
	rm -rf mini-crdb-data
