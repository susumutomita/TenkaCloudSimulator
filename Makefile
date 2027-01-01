GO ?= go
PYTHON ?= python3
BINARY := dist/tenkacloud-simulator
START_LISTEN ?= 127.0.0.1:4566
START_STATE ?= ./practice.db
START_TOKEN_FILE ?= ./simulator-token
GO_TEST_PACKAGES ?= ./...
COVERAGE_PROFILE ?= reports/coverage.out
KINESIS_VIDEO_JARS ?= $(CURDIR)/dist/kinesis-video-jars
export GO START_LISTEN START_STATE START_TOKEN_FILE

.PHONY: build dev start test-start test test-scripts test-go vet format-check before-commit e2e formal verify-assets cross-check
build:
	mkdir -p dist
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags='-s -w' -o $(BINARY) ./cmd/simulator

# Run in the workspace so rustup uses the pinned toolchain.
.PHONY: rust-build rust-check rust-lint rust-test
rust-build:
	cd rust && cargo build --locked --workspace --release

rust-check: rust-lint rust-test

# CI runs the two halves side by side.
rust-test:
	cd rust && cargo test --locked --workspace

rust-lint:
	python3 rust/check-rules.py
	cd rust && cargo fmt --all -- --check
	cd rust && cargo clippy --locked --workspace --all-targets -- -D warnings
	cd rust && cargo deny --locked check
	GOTOOLCHAIN=go1.26.12 CGO_ENABLED=0 $(GO) run -trimpath ./tools/catalogspec -check
	GOTOOLCHAIN=go1.26.12 CGO_ENABLED=0 $(GO) run -trimpath ./tools/catalogspec/expanded -check

# Optional native sidecar. Never a dependency of build/test/cross-check.
.PHONY: build-apple-helper
build-apple-helper:
	@test "$$(uname -s)-$$(uname -m)" = Darwin-arm64 || { echo 'Apple silicon macOS required'; exit 1; }
	mkdir -p dist
	xcrun swiftc -module-cache-path dist/apple-module-cache -parse-as-library -O -target arm64-apple-macos26.0 native/apple/main.swift -o dist/tenkacloud-apple-helper

# No helper means a synthetic process double; set APPLE_HELPER explicitly for
# real on-device acceptance. Neither target downloads a model or enables AI.
.PHONY: e2e-apple
e2e-apple: build
	$(PYTHON) test/e2e/apple_foundation_models.py $(if $(APPLE_HELPER),--helper "$(APPLE_HELPER)")

dev: build
	./$(BINARY)

start:
	@sh scripts/start.sh

test-start:
	$(PYTHON) test/start/check_start.py

test: test-scripts test-go
	$(PYTHON) scripts/check-coverage.py $(COVERAGE_PROFILE)

test-scripts:
	$(PYTHON) -m unittest discover -s scripts/verification -p 'test_*.py'
	$(PYTHON) -m unittest discover -s test/battle/image -p 'test_*.py'
	$(PYTHON) scripts/smithy-contracts.py --check
	$(PYTHON) scripts/test-smithy-contracts.py
	$(PYTHON) scripts/test-software-factory.py
	$(PYTHON) scripts/test-factory-acceptance.py
	$(PYTHON) scripts/factory_acceptance.py
	$(PYTHON) scripts/test-coverage-gate.py

test-go:
	mkdir -p reports
	# Packages each compile fixed WASM runtimes. Avoid cross-package CPU contention;
	# goroutine/race and deadline assertions inside each test remain unchanged.
	# CI names a file holding a -run pattern to run one share of a package's tests.
ifeq ($(strip $(GO_TEST_PACKAGES))|$(strip $(GO_TEST_RUN_FILE)),./...|)
	$(PYTHON) test/ci/run_module_go_tests.py "$(GO)" "$(COVERAGE_PROFILE)"
else
	$(GO) test -p 1 -race -coverpkg=./... -coverprofile=$(COVERAGE_PROFILE) $(if $(GO_TEST_RUN_FILE),-v -run "$$(cat '$(GO_TEST_RUN_FILE)')") $(GO_TEST_PACKAGES)
endif

vet:
	$(GO) vet ./...

format-check:
	@test -z "$$($(GO) fmt ./...)" || { echo 'Go formatting changed; review and rerun'; exit 1; }

verify-assets:
	$(PYTHON) scripts/check-assets.py

# What every change must pass, and all that CI runs for a pull request, in two
# minutes. The rules live in the structure of the code: the tree compiles and
# vets, the one binary starts, which binds each service specification to its
# official model and refuses what does not fit, and the generated files match
# their sources. `make test`, `make e2e` and `make formal` stay available.
.PHONY: structure structure-go structure-web
structure:
	$(MAKE) -j2 --output-sync=target structure-go structure-web

SERVICE_TABLE := docs/aws-catalog-services.md

# One set of build flags, so that vet and the build share the compiled packages.
structure-go: export CGO_ENABLED = 0
structure-go: export GOFLAGS := $(GOFLAGS) -trimpath
structure-go:
	$(MAKE) format-check build
	$(PYTHON) test/ci/starts.py $(BINARY)
	@./$(BINARY) --print-aws-catalog-services | cmp - $(SERVICE_TABLE) || { \
		echo '$(SERVICE_TABLE) differs from the specifications. Run: ./$(BINARY) --print-aws-catalog-services > $(SERVICE_TABLE)'; exit 1; }
	$(MAKE) vet
	$(GO) mod verify

SCALAR_OUTPUTS := internal/server/apidocs third_party/scalar.json third_party/scalar-bundled-packages.json \
	third_party/SCALAR-BUNDLED-NOTICES.txt internal/legal/assets/SCALAR-BUNDLED-NOTICES.txt \
	tools/scalar/bundle-inputs.json tools/scalar/bundle-digests.json third_party/color-picker-removal.json
CONSOLE_OUTPUTS := internal/server/web internal/legal/assets/CONSOLE-NOTICES.txt third_party/CONSOLE-NOTICES.txt \
	third_party/console-packages.json tools/console/bundle-inputs.json tools/console/bundle-digests.json

# Needs Node.js and the npm registry. Stage regenerated files before a local run.
structure-web: verify-assets
	npm ci --prefix tools/scalar --ignore-scripts --no-audit --no-fund
	npm ci --prefix tools/console --ignore-scripts --no-audit --no-fund
	node tools/scalar/build.mjs
	$(PYTHON) tools/scalar/notices.py
	node tools/console/build.mjs
	git diff --exit-code -- $(SCALAR_OUTPUTS) $(CONSOLE_OUTPUTS)
	npm audit --prefix tools/scalar --audit-level=high
	npm audit --prefix tools/console --audit-level=high

before-commit: structure-go verify-assets

e2e: build
	$(PYTHON) test/e2e/reflow_test.py
	$(PYTHON) test/e2e/check.py
	$(MAKE) test-start

# Optional Linux video acceptance. Provision dependencies before entering the
# loopback-only namespace; the standard E2E sweep still covers the catalog API.
.PHONY: prepare-kinesis-video-java e2e-kinesis-video
prepare-kinesis-video-java:
	$(PYTHON) -B test/e2e/kinesis_video_fragments.py --prepare-java "$(KINESIS_VIDEO_JARS)"

e2e-kinesis-video: build
	$(PYTHON) -B test/e2e/run_kinesis_video.py "$(BINARY)" "$(KINESIS_VIDEO_JARS)"

formal:
	$(PYTHON) scripts/check-formal.py

cross-check:
	$(PYTHON) scripts/check-cross-build.py

.PHONY: audit
audit: build
	$(PYTHON) test/e2e/audit.py

# Optional evidence wrappers; native gates and merge policy are unchanged.
.PHONY: verify verify_release
verify:
	$(PYTHON) scripts/verification/run.py fast

verify_release:
	$(PYTHON) scripts/verification/run.py release
