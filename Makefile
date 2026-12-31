VERSION ?= v1.0.0
BINARY  := ionmux
DIST    := dist
PREFIX  ?= $(shell if [ -d /opt/homebrew/bin ]; then echo /opt/homebrew/bin; else echo /usr/local/bin; fi)
LDFLAGS := -s -w -X main.version=$(VERSION) -X github.com/espresso20/ionmux/internal/updater.Version=$(VERSION)

.PHONY: build test install clean release-bins

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o "$(BINARY)" ./cmd/ionmux

test:
	@tmp_root=$$(mktemp -d); \
	trap 'rm -rf "$$tmp_root"' EXIT; \
	IONMUX_KEYSTORE="off" \
	IONMUX_DB_PATH="$$tmp_root/ionmux.db" \
	IONMUX_MODEL_CACHE="$$tmp_root/model_cache.json" \
	IONMUX_EVENT_LOG="$$tmp_root/events.log" \
	IONMUX_AGENT_MD="$$tmp_root/AGENT.md" \
	IONMUX_CONFIG_PATH="$$tmp_root/config.json" \
	go test -race -timeout 120s -count=1 ./...

install: build
	ln -sf "$(CURDIR)/$(BINARY)" "$(PREFIX)/$(BINARY)"

release-bins: clean
	mkdir -p $(DIST)
	cp LICENSE THIRD_PARTY_NOTICES.md $(DIST)/
	@for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		ext=""; if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		out="$(DIST)/$(BINARY)-$(VERSION)-$$os-$$arch$$ext"; \
		echo "Building $$out..."; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o "$$out" ./cmd/ionmux; \
		if [ "$$os" = "windows" ]; then \
			(cd $(DIST) && zip -q "$(BINARY)-$(VERSION)-$$os-$$arch.zip" "$$(basename $$out)" LICENSE THIRD_PARTY_NOTICES.md); \
		else \
			tar -C $(DIST) -czf "$(DIST)/$(BINARY)-$(VERSION)-$$os-$$arch.tar.gz" "$$(basename $$out)" LICENSE THIRD_PARTY_NOTICES.md; \
		fi; \
		rm -f "$$out"; \
	done
	rm -f $(DIST)/LICENSE $(DIST)/THIRD_PARTY_NOTICES.md
	cd $(DIST) && (command -v sha256sum >/dev/null && sha256sum *.tar.gz *.zip || shasum -a 256 *.tar.gz *.zip) > SHA256SUMS.txt
	ls -lh $(DIST)

clean:
	rm -rf $(DIST)
