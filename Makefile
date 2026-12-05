BINARY  := immich-google-photos-import
PKG     := ./cmd/$(BINARY)
OUTPUT  ?= $(BINARY)
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

.PHONY: help build install test vet fmt check dist clean release

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

build: ## Build the binary locally (override OUTPUT/GOOS/GOARCH as needed)
	go build -trimpath -ldflags "$(LDFLAGS)" -o "$(OUTPUT)" $(PKG)

install: ## Install the binary to GOPATH/bin
	go install -trimpath -ldflags "$(LDFLAGS)" $(PKG)

fmt: ## Format all Go files
	gofmt -w .

vet: ## Run go vet
	go vet ./...

test: ## Run tests with the race detector
	go test -race -count=1 ./...

check: vet test ## Verify formatting, vet, and tests
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files: $$unformatted"; \
		exit 1; \
	fi

dist: ## Build cross-platform release archives and checksums into dist/
	@set -eu; \
	ver="$(patsubst v%,%,$(VERSION))"; \
	rm -rf dist && mkdir -p dist; \
	root="$$(pwd)"; \
	for target in $(TARGETS); do \
		goos="$${target%/*}"; \
		goarch="$${target#*/}"; \
		stage="$$(mktemp -d)"; \
		ext=""; \
		if [ "$$goos" = "windows" ]; then ext=".exe"; fi; \
		CGO_ENABLED=0 GOOS="$$goos" GOARCH="$$goarch" \
			go build -trimpath -ldflags "$(LDFLAGS)" -o "$${stage}/$(BINARY)$${ext}" $(PKG); \
		cp README.md "$${stage}/"; \
		archive_base="$(BINARY)_$${ver}_$${goos}_$${goarch}"; \
		if [ "$$goos" = "windows" ]; then \
			(cd "$$stage" && zip -q -r "$${root}/dist/$${archive_base}.zip" "$(BINARY)$${ext}" README.md); \
		else \
			tar -C "$$stage" -czf "dist/$${archive_base}.tar.gz" "$(BINARY)$${ext}" README.md; \
		fi; \
		rm -rf "$$stage"; \
	done; \
	if command -v sha256sum >/dev/null 2>&1; then \
		(cd dist && sha256sum *.tar.gz *.zip > checksums.txt); \
	else \
		(cd dist && shasum -a 256 *.tar.gz *.zip > checksums.txt); \
	fi; \
	ls -lh dist

clean: ## Remove built binaries and dist artifacts
	rm -rf $(BINARY) dist/

release: check ## Tag and push a release (usage: make release VERSION=v0.1.0)
	@if ! echo "$(VERSION)" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$$'; then \
		echo "Error: pass a semver tag, e.g. make release VERSION=v0.1.0" >&2; \
		exit 1; \
	fi
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "Error: working tree is not clean. Commit or stash changes first." >&2; \
		exit 1; \
	fi
	git tag -a "$(VERSION)" -m "Release $(VERSION)"
	git push origin main "$(VERSION)"
