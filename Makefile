.PHONY: build test install
build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/quickrun ./cmd/quickrun
test:
	go test ./...
install: build
	./bin/quickrun install
