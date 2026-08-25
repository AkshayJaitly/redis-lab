BINARY := bin/redis-lab

.PHONY: all build run demo test lint fmt clean

all: lint test build

build:
	go build -o $(BINARY) ./cmd/server

run demo:
	go run ./cmd/server -demo

test:
	go test ./...

lint:
	@unformatted=$$(gofmt -l . | grep -v '^bin/' || true); \
	if [ -n "$$unformatted" ]; then \
		echo "gofmt needed:"; echo "$$unformatted"; exit 1; \
	fi
	go vet ./...

fmt:
	gofmt -w .

clean:
	rm -rf bin
