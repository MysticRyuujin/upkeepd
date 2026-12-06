GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/MysticRyuujin/upkeepd/internal/api.Version=$(VERSION)

GO_DIRS := api cmd docs internal
GOLANGCI_LINT_VERSION ?= v2.15.0
ACTIONLINT_VERSION ?= v1.7.12

.PHONY: all build web test test-integration lint lint-go lint-web lint-shell lint-actions \
	fmt clean docker up down dbgen dbgen-check

all: web build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o upkeepd ./cmd/upkeepd

web:
	cd web && npm ci && npm run build

# Unit tests only. Anything needing Postgres skips without TEST_DATABASE_URL.
# -race catches data races in the session and throttle paths; -count=1 keeps
# a stale cache from hiding a regression.
test:
	$(GO) test -race -count=1 ./...

# Spins up a throwaway Postgres with the same non-superuser role the compose
# stack creates, so RLS is exercised the way it is in production.
test-integration:
	./scripts/integration-test.sh

lint: lint-go lint-web lint-shell lint-actions

# golangci-lint runs vet as one of its linters, so this is the whole Go check.
# Pinned, because a floating version turns an unrelated commit into a red build.
lint-go:
	gofmt -l $(GO_DIRS) | tee /dev/stderr | (! read)
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

lint-web:
	cd web && npm run check
	cd web && npm run lint
	cd web && npm test

# The scripts carry the backup, restore, and smoke paths, which are the ones
# nobody exercises by hand until they are needed.
lint-shell:
	shellcheck -x scripts/*.sh deploy/postgres/init/*.sh

lint-actions:
	$(GO) run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

# Regenerate the type-safe DB layer after touching migrations or queries.
# dbgen-check fails when the checked-in output is stale; CI runs it.
dbgen:
	sqlc generate

dbgen-check:
	sqlc generate
	git diff --exit-code -- internal/store/dbgen

fmt:
	gofmt -w $(GO_DIRS)

clean:
	rm -f upkeepd
	rm -rf internal/web/static/dist web/dist

docker:
	docker build -t upkeepd:$(VERSION) --build-arg VERSION=$(VERSION) .

up:
	docker compose up -d

down:
	docker compose down
