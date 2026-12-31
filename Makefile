GO := $(shell if [ -x /opt/homebrew/bin/go ]; then echo /opt/homebrew/bin/go; else command -v go; fi)
PYTHON ?= python3
HOST ?=
PINEA_HOST ?= $(HOST)
PROXY ?=

DISPLAY_HOST_FLAG := $(if $(strip $(HOST)),--host $(HOST),)
PROXY_FLAG := $(if $(strip $(PROXY)),--proxy $(PROXY),)

define REQUIRE_HOST
	@[ -n "$(strip $(PINEA_HOST))" ] || { echo "Error: HOST or PINEA_HOST must be set explicitly (e.g. HOST=192.168.1.50)"; exit 2; }
endef

.PHONY: build-gud-arm64 build-b-arm64 deploy-b deploy \
	build-go-arm64 build-all-arm64 build-all-arm64-legacy deploy-legacy \
	build-win-display build-all build-go-local test-go test-py test-host test-all \
	run-mock display display-virtual \
	install-hermes-legacy bench-hermes-legacy install-codex-legacy install-crush-legacy probe-clis-legacy \
	install-macos uninstall-macos clean

build-gud-arm64:
	@mkdir -p dist
	cd core-go && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o ../dist/pinea-gud-arm64 ./cmd/pinea-gud
	@ls -lh dist/pinea-gud-arm64

# Architecture B: bundle device-app + pinea-gud ONLY (excludes pinea-core and Crush).
build-b-arm64: build-gud-arm64

deploy-b: build-b-arm64
	$(REQUIRE_HOST)
	HOST=$(PINEA_HOST) bash device-app/scripts/deploy.sh --arch-b --host $(PINEA_HOST)

deploy: deploy-b

# Legacy Architecture A targets (pinea-core + Crush + optional network tools)
build-go-arm64:
	@mkdir -p dist
	cd core-go && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o ../dist/pinea-core-arm64 ./cmd/pinea-core
	@ls -lh dist/pinea-core-arm64

build-all-arm64-legacy: build-go-arm64 build-gud-arm64

build-all-arm64: build-all-arm64-legacy

deploy-legacy: build-all-arm64-legacy
	$(REQUIRE_HOST)
	HOST=$(PINEA_HOST) bash device-app/scripts/deploy.sh --legacy --host $(PINEA_HOST)

build-win-display:
	@mkdir -p dist
	cd core-go && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o ../dist/pinea-win-display-amd64.exe ./cmd/pinea-win-display
	@ls -lh dist/pinea-win-display-amd64.exe

build-all: build-b-arm64 build-win-display

build-go-local:
	@mkdir -p dist
	cd core-go && $(GO) build -o ../dist/pinea-gud ./cmd/pinea-gud
	@ls -lh dist/pinea-gud

test-go:
	cd core-go && $(GO) test -v -race ./...

test-py:
	PYTHONPATH=device-app $(PYTHON) -m unittest discover -s tests -v

test-host:
	cd host-bridge && PYTHONPATH=src $(PYTHON) -m unittest discover -s tests -v

test-all: test-go test-py test-host

run-mock:
	PYTHONPATH=device-app $(PYTHON) device-app/main.py --mock $(ARGS)

display:
	PYTHONPATH=host-bridge/src $(PYTHON) -m pinea_host.cli display $(DISPLAY_HOST_FLAG) $(ARGS)

display-virtual:
	PYTHONPATH=host-bridge/src $(PYTHON) -m pinea_host.cli display --virtual $(DISPLAY_HOST_FLAG) $(ARGS)

install-hermes-legacy:
	$(REQUIRE_HOST)
	PINEA_HOST=$(PINEA_HOST) bash scripts/install_device_hermes.sh $(PROXY_FLAG) $(ARGS)

bench-hermes-legacy:
	$(REQUIRE_HOST)
	PINEA_HOST=$(PINEA_HOST) bash scripts/install_device_hermes.sh --bench $(PROXY_FLAG) $(ARGS)

install-codex-legacy:
	$(REQUIRE_HOST)
	PINEA_HOST=$(PINEA_HOST) bash scripts/install_device_clis.sh --codex $(PROXY_FLAG) $(ARGS)

install-crush-legacy:
	$(REQUIRE_HOST)
	PINEA_HOST=$(PINEA_HOST) bash scripts/install_device_crush.sh $(PROXY_FLAG) $(ARGS)

probe-clis-legacy:
	$(REQUIRE_HOST)
	PINEA_HOST=$(PINEA_HOST) bash scripts/install_device_clis.sh --probe $(PROXY_FLAG) $(ARGS)

install-macos:
	bash host-bridge/macos/install-macos.sh

uninstall-macos:
	bash host-bridge/macos/uninstall-macos.sh

clean:
	rm -rf dist
