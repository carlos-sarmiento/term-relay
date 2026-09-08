.PHONY: build web test e2e check release

VERSION := $(shell cat VERSION)

build: web
	go build -trimpath -ldflags '-X main.version=$(VERSION)' -o bin/term-relay ./cmd/term-relay

web:
	cd web && npm ci --ignore-scripts --no-fund && npm run build

test:
	go test ./...

e2e: build
	go build -o bin/term-relay-browser-fixture ./web/e2e/fixture
	cd web && npm run test:e2e

check: build
	cd web && npm run test:appearance
	go vet ./...
	go test -race ./...

release: web
	bash scripts/package-release.sh
