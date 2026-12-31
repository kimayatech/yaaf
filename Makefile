.PHONY: build build-go build-ts antigravity test test-e2e test-browser dev site clean
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# The visual spec's pixel baselines were rendered on CI's Linux runner and won't
# match other machines, so browser tests leave it out by default.
# `make test-browser YAAF_VISUAL=1` includes it.
YAAF_VISUAL ?= 0

build: build-go build-ts
	@$(MAKE) --no-print-directory antigravity || echo "warning: Google's Antigravity SDK was not installed, so the antigravity-sdk harness (Gemini) will not run. Fix the error above and run: make antigravity"

# yaaf-sandbox is for Linux on every machine: the docker driver starts it in containers.
build-go:
	mkdir -p bin
	CGO_ENABLED=0 go build -buildvcs=false -ldflags "-X main.version=$(VERSION)" -o bin/yaaf ./cli/cmd/yaaf
	CGO_ENABLED=0 go build -buildvcs=false -o bin/yaaf-controlplane ./control-plane/cmd/yaaf-controlplane
	CGO_ENABLED=0 go build -buildvcs=false -o bin/yaaf-dataplane ./runtime/cmd/yaaf-dataplane
	CGO_ENABLED=0 GOOS=linux go build -buildvcs=false -o bin/yaaf-sandbox-linux-$$(go env GOARCH) ./runtime/cmd/yaaf-sandbox

build-ts:
	npm run build

# Google's Antigravity SDK for the Gemini worker, in a virtual environment beside it. Needs Python 3.10 or later.
AGY := workers/worker-antigravity
antigravity: $(AGY)/.venv/installed

$(AGY)/.venv/installed: $(AGY)/requirements.txt
	python3 -m venv $(AGY)/.venv
	$(AGY)/.venv/bin/python -m pip install --quiet --disable-pip-version-check -r $(AGY)/requirements.txt
	touch $@

test:
	CGO_ENABLED=0 go test ./...

test-e2e: build-ts
	CGO_ENABLED=0 go test -v -count=1 ./e2e/...

test-browser: build
	YAAF_VISUAL=$(YAAF_VISUAL) npm run test:browser

dev: build-go build-ts
	./bin/yaaf dev

# The documentation site, in docs-site/dist. See docs-site/README.md.
site:
	cd docs-site && npm ci --no-audit --no-fund && npm run build
	node docs-site/scripts/check-links.mjs

clean:
	rm -rf bin .yaaf playwright-report test-results
