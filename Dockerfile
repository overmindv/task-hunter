# ---- Build stage ----
FROM golang:1.27.4-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64

ARG GOPROXY
ENV GOPROXY=${GOPROXY:-https://proxy.golang.org,direct}
ARG GO_BUILD_PARALLEL=2
ENV GOFLAGS=-p=${GO_BUILD_PARALLEL}

RUN apk add --no-cache git ca-certificates

WORKDIR /app

# Копируем модули для кеширования зависимостей
COPY go.mod go.sum ./
RUN --mount=type=cache,id=overmindv-gomod,target=/go/pkg/mod go mod download

# Копируем исходный код
COPY . .

# Сборка бинарника
RUN --mount=type=cache,id=overmindv-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=overmindv-gobuild,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /app/task-hunter ./cmd/task-hunter
# Telegram-сбор отключён: cmd/telegram-session и internal/parser/source/telegram
# компилируются только с тегом //go:build telegram, поэтому gotd/td (крупная
# зависимость, из-за которой компилятор падал по OOM) в обычную сборку не входит.
# Код не удалён — лежит в репозитории. Чтобы вернуть малопотребляемый вариант:
#   go build -tags telegram ./cmd/telegram-session

# ---- Run stage ----
FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata wget

WORKDIR /app

# Копируем бинарник
COPY --from=builder /app/task-hunter /usr/local/bin/task-hunter
# telegram-session не копируется (см. комментарий у сборки выше) — Telegram отключён.

# Копируем миграции
COPY --from=builder /app/migrations ./migrations

# Пользователь без root
RUN addgroup -S -g 10001 taskhunter \
    && adduser -S -D -H -u 10001 -G taskhunter taskhunter \
    && mkdir -p /var/lib/task-hunter \
    && chown -R taskhunter:taskhunter /var/lib/task-hunter
USER taskhunter

# Точка входа
EXPOSE 8080
ENTRYPOINT ["task-hunter"]
