BINARY  := agent-jobs
PKG     := github.com/xanderwasserman/agent-jobs
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X $(PKG)/internal/cli.Version=$(VERSION)
GOBUILD := CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)"
SCRIPTS := install.sh examples/engines/template examples/forge/gitlab-hook $(wildcard internal/*/testdata/*.sh)
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

.PHONY: all build test lint fmt dist clean

all: lint test build

build:
	$(GOBUILD) -o bin/$(BINARY) ./cmd/agent-jobs

test:
	go test -race ./...

lint:
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi
	go vet ./...
	shellcheck $(SCRIPTS)

fmt:
	gofmt -w .

dist:
	@mkdir -p dist && rm -f dist/checksums.txt
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		echo "building $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch $(GOBUILD) -o dist/$(BINARY)-$$os-$$arch ./cmd/agent-jobs || exit 1; \
	done
	@if command -v sha256sum >/dev/null 2>&1; then sum="sha256sum"; \
	elif command -v shasum >/dev/null 2>&1; then sum="shasum -a 256"; \
	else echo "dist: sha256sum or shasum is required to write checksums.txt" >&2; exit 1; fi; \
	cd dist && $$sum $(BINARY)-* > checksums.txt

clean:
	rm -rf bin dist
