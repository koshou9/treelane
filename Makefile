GO ?= go
BINARY := bin/treelane
CMD := ./cmd/treelane
VERSION ?= v0.1.1
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test test-race vet fmt cross-check release clean

build:
	@mkdir -p $(dir $(BINARY))
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(CMD)

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

cross-check:
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64; do \
		goos=$${target%/*}; goarch=$${target#*/}; \
		ext=""; [ "$$goos" = "windows" ] && ext=".exe"; \
		echo "checking $$goos/$$goarch"; \
		GOOS=$$goos GOARCH=$$goarch CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o "$$tmp/treelane-$$goos-$$goarch$$ext" $(CMD) || exit 1; \
	done
	GOOS=windows GOARCH=amd64 $(GO) vet ./...

release:
	./scripts/release.sh "$(VERSION)"

clean:
	rm -rf bin dist coverage.out coverage.txt coverage.html treelane treelane.exe
