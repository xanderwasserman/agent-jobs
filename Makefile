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
	@mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; \
		echo "building $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch $(GOBUILD) -o dist/$(BINARY)-$$os-$$arch ./cmd/agent-jobs || exit 1; \
	done
	cd dist && sha256sum $(BINARY)-* > checksums.txt

clean:
	rm -rf bin dist
