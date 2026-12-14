BINARY  ?= bin/bot
IMAGE   ?= smart_transcription-bot
TAG     ?= $(shell git rev-parse HEAD 2>/dev/null || echo dev)
MODE    ?= telegram
DOCKER  ?= docker
COMPOSE ?= $(DOCKER) compose

.DEFAULT_GOAL := help
.PHONY: help generate fmt fmt-check vet test test-race test-integration check build run db-up \
	docker-build up down logs clean

help: ## Показать цели
	@awk 'BEGIN {FS = ":.*## "} /^[a-z-]+:.*## / {printf "  %-17s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

generate: ## Сгенерировать код БД через sqlc
	go generate ./internal/postgres

fmt: ## Отформатировать код
	gofmt -w .

fmt-check: ## Проверить форматирование
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then echo "Нужен gofmt:"; echo "$$unformatted"; exit 1; fi

vet: generate ## Запустить go vet
	go vet ./...

test: generate ## Тесты; с TEST_DATABASE_URL также интеграционные
	go test -count=1 ./...

test-race: generate ## Тесты с детектором гонок
	go test -race -count=1 ./...

test-integration: generate ## Все тесты с -race, требует TEST_DATABASE_URL
	@if [ -z "$$TEST_DATABASE_URL" ]; then echo "Задайте TEST_DATABASE_URL"; exit 1; fi
	go test -race -count=1 ./...

check: fmt-check vet test-race ## Проверки CI: форматирование, vet и тесты с -race

build: generate ## Собрать статический бинарник (BINARY=bin/bot)
	CGO_ENABLED=0 go build -mod=readonly -trimpath -o $(BINARY) ./cmd/bot

run: generate db-up ## Запустить бота на хосте с .env (MODE=telegram|worker)
	set -a && . ./.env && set +a && go run ./cmd/bot $(MODE)

db-up: ## Поднять только PostgreSQL из compose.yaml
	$(COMPOSE) up -d --wait postgres

docker-build: ## Собрать Docker-образ с тегами TAG (коммит) и latest
	$(DOCKER) build -t $(IMAGE):$(TAG) -t $(IMAGE):latest .

up: ## Запустить бота и PostgreSQL в Docker Compose
	$(COMPOSE) up -d --build --wait

down: ## Остановить Docker Compose, данные остаются в томе
	$(COMPOSE) down

logs: ## Логи бота в Docker Compose
	$(COMPOSE) logs -f bot

clean: ## Удалить бинарник и сгенерированный код
	rm -rf bin internal/postgres/db
