BIN      := bin/n2t
PKG      := ./cmd/n2t
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -s -w -X main.version=$(VERSION)

.PHONY: run test lint vet build build-arm64 build-all hooks clean

run: ## Start the web UI
	go run $(PKG) serve

test: ## Run unit tests with the race detector
	go test -race ./...

vet:
	go vet ./...

lint: vet ## go vet + golangci-lint
	golangci-lint run ./...

build: ## Build for this machine
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) $(PKG)

build-arm64: ## Build for Linux ARM64 (e.g. a small cloud VM)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-arm64 $(PKG)

hooks: ## Install the gitleaks pre-commit hook
	install -m 0755 scripts/pre-commit .git/hooks/pre-commit
	@echo "pre-commit hook installed (needs gitleaks: brew install gitleaks)"

clean:
	rm -rf bin dist
