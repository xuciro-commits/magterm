.PHONY: build app test install upgrade
build:
	@if [ "$$(uname -s)" = "Darwin" ]; then \
		./scripts/package-macos-app.sh; \
	else \
		mkdir -p bin && CGO_ENABLED=0 go build -tags nethttpomithttp2 -trimpath -ldflags="-s -w" -o bin/magterm ./cmd/magterm; \
	fi
app:
	./scripts/package-macos-app.sh
test:
	go test ./...
install: build
	./bin/magterm install
upgrade: build
	./bin/magterm reload

.PHONY: hooks fast check verify
hooks:
	git config core.hooksPath .githooks
	chmod +x .githooks/pre-commit .githooks/commit-msg

fast:
	@bash .githooks/pre-commit

check:
	go build ./...
	go vet ./...
	@test -z "$$(gofmt -l cmd internal plugins)"
	@find internal/gateway/web plugins -name '*.js' -type f -exec sh -c 'for f do node --check "$$f" || exit 1; done' sh {} +
	git diff --check
	git diff --cached --check
	node scripts/check-web-injection.mjs
	node --test scripts/*.test.mjs
	go test ./internal/gateway -run '^TestPrimitiveSchemaGolden$$' -count=1

verify: check test
	mkdir -p bin
	CGO_ENABLED=0 go build -tags nethttpomithttp2 -trimpath -ldflags="-s -w" -o bin/magterm ./cmd/magterm
	CGO_ENABLED=0 go build -tags nethttpomithttp2 -trimpath -ldflags="-s -w" -o bin/magterm-agent ./cmd/magterm-agent
	node scripts/smoke.mjs
	node scripts/instance-isolation-smoke.mjs bin/magterm
	@if [ -n "$$MAGTERM_PLAYWRIGHT" ]; then node scripts/routing-smoke.mjs; else echo "缺少 MAGTERM_PLAYWRIGHT，浏览器验收未运行"; exit 1; fi


.PHONY: release-plan release
release-plan release: export VERSION := $(VERSION)
release-plan:
	@node scripts/release.mjs plan "$$VERSION"
release:
	@node scripts/release.mjs release "$$VERSION"

.PHONY: issue-close-release
issue-close-release:
	@node scripts/issue-release.mjs "$(VERSION)"

.PHONY: smoke-mobile
smoke-mobile:
	node scripts/mobile-live-smoke.mjs

.PHONY: flywheel
flywheel:
	@node scripts/flywheel.mjs --mine
