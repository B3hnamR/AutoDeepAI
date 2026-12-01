# Everyday commands for AutoDeepAI.
#
# On Windows, `go test -race` needs `ld.exe`: the mingw runtime from scoop only
# ships ld.bfd.exe, so the race-linked build fails with "cannot find 'ld'".
# `make race-shim` drops in a copy under the expected name (idempotent, but run
# it again after scoop updates mingw).

BIN     := bin
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo 1.0.0)
LDFLAGS := -s -w -X main.version=$(VERSION)

GOFILES := find . -name '*.go' -not -path './.git/*'

.PHONY: all build desktop probe test test-race race-shim vet fmt lint cover bench docker clean

all: build

## build: Build the gateway
build:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/autodeepai ./cmd/autodeepai

## desktop: Build the double-clickable Windows app (requires WebView2 Runtime to run)
desktop:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS) -H windowsgui -X main.desktopDefault=true" -o $(BIN)/AutoDeepAI-Desktop.exe ./cmd/autodeepai

## probe: Build the upstream-probing CLI
probe:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/probe ./cmd/probe

## test: Run the tests
test:
	go test -count=1 ./...

## test-race: Run the race detector (needs a working C toolchain)
test-race: race-shim
	go test -race -count=1 ./...

## race-shim: Add the missing ld.exe on Windows/mingw (no-op elsewhere)
race-shim:
	@sh scripts/ci/race-shim.sh

## vet: Static analysis
vet:
	go vet ./...

## fmt: Format the Go sources
fmt:
	$(GOFILES) -print0 | xargs -0 gofmt -w

## lint: Same checks as CI (formatting + vet + tests)
lint:
	@sh scripts/ci/lint.sh

## cover: Coverage (-coverpkg counts cross-package calls: the gateway translation
##        layer is covered mostly end to end through server)
cover:
	go test -coverpkg=./internal/... -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | tail -1

## bench: Performance baselines (account selection / account paging / all-busy detection)
bench:
	go test -run '^$$' -bench . -benchmem ./internal/core/pool ./internal/core/store

## docker: Build the container image
docker:
	docker build --build-arg VERSION=$(VERSION) -t autodeepai:$(VERSION) .

## clean: Remove build output (release bundles and coverage files included)
clean:
	rm -rf $(BIN) dist coverage.out
