# RustDesk Relay Manager — developer entry points (see manage.sh for operations).
SHELL := /bin/bash
.DEFAULT_GOAL := help

.PHONY: help build build-manager build-hbbs test test-unit test-perf lint check-config fetch-upstream check-update overlay-verify fmt audit clean

help:
	@echo "Targets:"
	@echo "  make build          build Go manager + patched hbbs (scripts/build.sh)"
	@echo "  make build-manager  build only build/relay-manager"
	@echo "  make build-hbbs     fetch + inject + audit + build build/hbbs"
	@echo "  make test           full automated suite (scripts/test.sh)"
	@echo "  make test-unit      Go unit/API tests + python tool tests"
	@echo "  make test-perf      include the performance suite (100 nodes / 10s)"
	@echo "  make lint           gofmt + go vet + python compile"
	@echo "  make fetch-upstream fetch official source (UPSTREAM_VERSION=x.y.z optional)"
	@echo "  make check-update   check GitHub for a newer official stable release"
	@echo "  make overlay-verify static audit of the injected overlay scope"
	@echo "  make check-config   validate config/config.example.yaml"
	@echo "  make fmt            gofmt -w manager"
	@echo "  make clean          remove build artifacts (keeps upstream/)"

build:
	./scripts/build.sh $(if $(DEBUG),--debug,)

build-manager:
	./scripts/build.sh --manager-only

build-hbbs:
	./scripts/build.sh --hbbs-only $(if $(UPSTREAM_VERSION),--version $(UPSTREAM_VERSION),)

test:
	./scripts/test.sh $(if $(PERF),--perf,)

test-unit:
	./scripts/test.sh --unit

test-perf:
	./scripts/test.sh --perf

lint:
	@cd manager && test -z "$$(gofmt -l .)" || { echo "gofmt needed:"; gofmt -l .; exit 1; }
	@cd manager && go vet ./...
	@python3 -m py_compile overlay/inject.py overlay/verify.py scripts/check-update.py
	@for f in manage.sh scripts/*.sh tests/compatibility/run.sh; do bash -n "$$f" || exit 1; done
	@echo "lint OK"

fmt:
	cd manager && gofmt -w .

fetch-upstream:
	./scripts/fetch-upstream.sh $(if $(UPSTREAM_VERSION),--version $(UPSTREAM_VERSION),)

check-update:
	./scripts/check-update.py

overlay-verify:
	@v=$$(cat upstream/CURRENT 2>/dev/null || echo 1.1.16); python3 overlay/verify.py audit --upstream upstream/rustdesk-server-$$v

check-config:
	@./build/relay-manager -config config/config.example.yaml -check-config 2>/dev/null || { echo "build the manager first: make build-manager"; exit 1; }

clean:
	rm -rf build/reports build/relay-manager build/hbbs tests/compatibility/tmp tests/compatibility/harness/target
