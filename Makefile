.PHONY: build app test install
build:
	@if [ "$$(uname -s)" = "Darwin" ]; then \
		./scripts/package-macos-app.sh; \
	else \
		mkdir -p bin && CGO_ENABLED=0 go build -trimpath -o bin/magterm ./cmd/magterm; \
	fi
app:
	./scripts/package-macos-app.sh
test:
	go test ./...
install: build
	./bin/magterm install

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
	@find internal/gateway/web plugins -name '*.js' -type f -exec node --check {} \;
	git diff --check
	git diff --cached --check
	node --test scripts/check-commit-msg.test.mjs

verify: check test
	mkdir -p bin
	CGO_ENABLED=0 go build -o bin/magterm ./cmd/magterm
	node scripts/smoke.mjs
	@if [ -n "$$MAGTERM_PLAYWRIGHT" ]; then node scripts/routing-smoke.mjs; else echo "缺少 MAGTERM_PLAYWRIGHT，浏览器验收未运行"; exit 1; fi
