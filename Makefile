.PHONY: build test check

build:
	mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -o bin/velod ./cmd/velod
	CGO_ENABLED=0 go build -trimpath -o bin/veloctl ./cmd/veloctl

test:
	go test -race ./...
	npm test

check:
	go vet ./...
	npm run check
