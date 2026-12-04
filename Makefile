# SPDX-License-Identifier: MIT
# EV-Zero build (SPEC §2.5). Requires Go >= 1.21 (the pinned toolchain is fetched automatically),
# qemu-user (qemu-arm) for test-arm/check-arch, file(1), and python3 with python3-cryptography for
# interop.

export GOTOOLCHAIN ?= go1.27.4
VERSION           ?= $(shell git describe --tags --dirty --always 2>/dev/null || echo 0.0.0-dev)
SOURCE_DATE_EPOCH ?= $(shell git log -1 --format=%ct 2>/dev/null || echo 0)
BUILD_TIME        := $(shell date -u -d @$(SOURCE_DATE_EPOCH) +%Y-%m-%dT%H:%M:%SZ)
PKG               := github.com/Picardas/ev-zero
LDFLAGS           := -s -w -buildid= -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.BuildTime=$(BUILD_TIME)
PI_ENV            := CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6
QEMU              ?= qemu-arm -cpu arm1176
FUZZTIME          ?= 60s
HOST              ?=
ARGS              ?=

.PHONY: all pi host vet test test-arm fuzz interop proto check-arch repro-check check-private test-scripts deploy device-check clean

all: pi

pi:
	$(PI_ENV) go build -trimpath -ldflags '$(LDFLAGS)' -o build/pi/ev-zero ./cmd/ev-zero

host:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o build/host/ev-zero ./cmd/ev-zero

vet:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "gofmt needed"; exit 1; }
	go vet ./...
	@if command -v staticcheck >/dev/null; then staticcheck ./...; else echo "staticcheck not installed; skipping"; fi

test: vet
	go test -race ./...

test-arm:
	$(PI_ENV) go test -exec '$(QEMU)' ./...

fuzz:
	@for pkg in $$(go list ./...); do \
	  for f in $$(go test -list '^Fuzz' $$pkg 2>/dev/null | grep '^Fuzz'); do \
	    echo "== $$pkg $$f"; go test -run '^$$' -fuzz "^$$f$$" -fuzztime $(FUZZTIME) $$pkg || exit 1; \
	  done; done

interop: host
	python3 -I tools/esphome_client.py --self-test build/host/ev-zero
	python3 -I tools/test_ev_zero_backfill.py --binary build/host/ev-zero

proto:
	bash scripts/gen-proto.sh

check-arch: pi
	file build/pi/ev-zero | grep -q 'ELF 32-bit LSB executable, ARM, EABI5.*statically linked'
	$(QEMU) build/pi/ev-zero version
	@echo "check-arch: OK (static ARM EABI5, runs on arm1176)"

repro-check:
	$(PI_ENV) go build -trimpath -ldflags '$(LDFLAGS)' -o build/repro/a ./cmd/ev-zero
	$(PI_ENV) go build -a -trimpath -ldflags '$(LDFLAGS)' -o build/repro/b ./cmd/ev-zero
	cmp build/repro/a build/repro/b
	@echo "repro-check: OK (two builds are byte-identical)"

check-private:
	bash scripts/check-private.sh

# Shell tests (SPEC §13.3): the Wi-Fi watchdog against stubs, install.sh --sd-root against a fixture,
# the image builder's config checks and verify-image.sh, plus shellcheck when installed.
test-scripts:
	bash scripts/test-wifi-watchdog.sh
	bash scripts/test-timesyncd-hook.sh
	bash scripts/test-install.sh
	bash scripts/test-image-builder.sh
	@if command -v shellcheck >/dev/null; then shellcheck -x deploy/*.sh scripts/*.sh tools/image-builder/*.sh; else echo "shellcheck not installed; skipping"; fi

deploy: pi
	@test -n "$(HOST)" || { echo "usage: make deploy HOST=user@charger [ARGS=...]"; exit 2; }
	ssh $(HOST) 'mkdir -p ev-zero-deploy'
	scp -q build/pi/ev-zero deploy/* LICENSE NOTICE $(HOST):ev-zero-deploy/
	@echo "Installing on the Pi. This carries on if the connection drops; the output is kept in /root/ev-zero-install.log."
	ssh -t $(HOST) 'd=$$HOME/ev-zero-deploy; sudo systemd-run --unit=ev-zero-install --collect --wait --quiet bash "$$d/install-detached.sh" --live --from "$$d" $(ARGS); sudo cat /root/ev-zero-install.log && sudo rm -f /root/ev-zero-install.log'

# Read-only on-device check after an install or a first boot (SPEC §13.4). Changes nothing.
device-check:
	@test -n "$(HOST)" || { echo "usage: make device-check HOST=user@charger"; exit 2; }
	ssh $(HOST) 'sudo bash -s' < scripts/device-check.sh

clean:
	go clean -cache -testcache >/dev/null 2>&1 || true
	find build -mindepth 1 -delete 2>/dev/null || true
