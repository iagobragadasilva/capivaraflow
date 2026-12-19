WEB     := internal/ui/web
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X capivaraflow/internal/app.Version=$(VERSION)

.PHONY: build web backend release dev dev-web test cover e2e check clean

build: web backend ## frontend + single binary in dist/capi

web:
	cd $(WEB) && bun install --frozen-lockfile && bun run build

backend:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/capi .

# Release binaries for Linux (amd64, arm64), named as the installer and the
# updater expect (capi_linux_<arch>), plus SHA256SUMS. Run `make web` first.
# Other targets build too: make release PLATFORMS="darwin/arm64 windows/amd64".
PLATFORMS ?= linux/amd64 linux/arm64
release:
	mkdir -p dist/release
	cd dist/release && rm -f capi_* && : > SHA256SUMS
	for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		name=capi_$${os}_$${arch}$$ext; echo "building $$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/release/$$name . || exit 1; \
		(cd dist/release && sha256sum $$name >> SHA256SUMS); \
	done

dev: ## backend on :7731 (run `make dev-web` in another terminal for hot reload on :5173)
	@test -n "$$CAPIVARAFLOW_MASTER_KEY$$CAPIVARAFLOW_MASTER_KEY_FILE" || { echo "Set CAPIVARAFLOW_MASTER_KEY first (generate one with: go run . keygen)"; exit 1; }
	go run . serve

dev-web:
	cd $(WEB) && bun run dev

test:
	go test ./...

# The coverage rule (AGENTS.md): 80% of what this branch changes against
# origin/main, and a total not below .coverage-baseline.
cover:
	go test -coverpkg=./... -coverprofile=cover.out ./...
	go run ./scripts/covercheck -profile cover.out -base origin/main

# Browser tests on a throwaway server built from this tree.
e2e: build
	cd $(WEB) && CAPI_BIN=$(CURDIR)/dist/capi bunx playwright test

check: test
	go vet ./...
	cd $(WEB) && bun run check

clean:
	rm -rf dist $(WEB)/build/_app
