.PHONY: build run test test-race test-integration bench vet docker-up docker-down docker-logs loadtest clean

APP_NAME := snipscale
BINARY   := bin/$(APP_NAME)

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/server

run:
	go run ./cmd/server

vet:
	go vet ./...

test:
	go test -v ./...

test-race:
	go test -race -count=1 -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | tail -n 1

test-integration:
	TEST_REDIS_ADDR=$${TEST_REDIS_ADDR:-localhost:6379} go test -race -v ./internal/ratelimit/...

bench:
	go test -bench=. -benchmem ./internal/base62/...

docker-up:
	docker compose up --build -d

docker-down:
	docker compose down -v

docker-logs:
	docker compose logs -f app

loadtest:
	chmod +x scripts/loadtest.sh && ./scripts/loadtest.sh

clean:
	rm -rf bin coverage.out
