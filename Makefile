.PHONY: build test vet docker-build up down

build:
	CGO_ENABLED=0 go build -trimpath -o feedback ./cmd/feedback

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

docker-build:
	docker compose build

up:
	docker compose up -d --build

down:
	docker compose down
