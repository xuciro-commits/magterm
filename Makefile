.PHONY: build app test install
build:
	@if [ "$$(uname -s)" = "Darwin" ]; then \
		./scripts/package-macos-app.sh; \
	else \
		mkdir -p bin && CGO_ENABLED=0 go build -trimpath -o bin/quickrun ./cmd/quickrun; \
	fi
app:
	./scripts/package-macos-app.sh
test:
	go test ./...
install: build
	./bin/quickrun install
