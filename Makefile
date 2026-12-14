VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Resolved by the shell: make itself can pick up a directory named "docker" on PATH.
DOCKER ?= $(shell command -v docker)
TEST_DB_URL ?= postgres://postgres:test@127.0.0.1:55432/ccstore_test

.PHONY: build test test-db db-up db-down lint

build:
	go build -ldflags "-X main.version=$(VERSION)" -o bin/ccstore ./cmd/ccstore

# Unit tests only (e2e is skipped without a database).
test:
	go vet ./...
	go test ./...

# Everything, against a throwaway Postgres container (make db-up first).
test-db:
	go vet ./...
	CCSTORE_TEST_DATABASE_URL=$(TEST_DB_URL) go test -count=1 ./...

db-up:
	$(DOCKER) run -d --name ccstore-testdb -e POSTGRES_PASSWORD=test -e POSTGRES_DB=ccstore_test \
		-p 127.0.0.1:55432:5432 postgres:17
	@echo "waiting for postgres"; until $(DOCKER) exec ccstore-testdb pg_isready -q; do sleep 1; done

db-down:
	$(DOCKER) rm -f ccstore-testdb
