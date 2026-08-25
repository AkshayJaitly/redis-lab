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

# ── docker ────────────────────────────────────────────────────────────
.PHONY: docker-build docker-up docker-down docker-seed docker-logs

docker-build:
	docker compose build

docker-up:
	docker compose up -d
	@echo "explorer:   http://localhost:$${EXPLORER_PORT:-8080}"
	@echo "playground: http://localhost:$${EXPLORER_PORT:-8080}/playground/"

docker-seed:
	docker compose run --rm seed

docker-logs:
	docker compose logs -f explorer

docker-down:
	docker compose down
