VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
DATA_DIR ?= data

.PHONY: css css-watch build run test docker up down clean

node_modules: package.json
	npm install
	@touch node_modules

css: node_modules
	npm run build:css

css-watch: node_modules
	npm run watch:css

build: css
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/mongoview ./cmd/mongoview

run:
	MONGOVIEW_DATA_DIR=$(DATA_DIR) go run ./cmd/mongoview

test:
	go test ./...

docker:
	docker build --build-arg VERSION=$(VERSION) -t mongoview:latest .

up:
	docker compose up -d --build

down:
	docker compose down

clean:
	rm -rf bin dist
