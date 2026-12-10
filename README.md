# task-hunter

Сервис Overmindv для асинхронного сбора кандидатов задач. `task-hunter` владеет очередью collection jobs и Telegram checkpoint'ами, а нормализованные кандидаты передаёт владельцу задач `tasks` через защищённый batch API.

## Потоки

- Cron в UTC (по умолчанию `0 */6 * * *`) только ставит Telegram job в PostgreSQL.
- При первом запуске канал без checkpoint получает bootstrap за последние 24 часа.
- При частичной ошибке импорта worker повторяет только кандидатов без окончательного ответа.
  Уже принятые, дубликаты и окончательно отклонённые кандидаты в том же задании повторно
  не отправляются после перезапуска worker. Если ошибка сохраняется, задание возвращается
  в очередь с паузой в минуту. Следующий плановый сбор по тому же каналу ждёт, пока
  предыдущие кандидаты будут обработаны, и не перескакивает через пропущенное сообщение.
- Ручной admin job принимает до 20 прямых HTTPS-ссылок Codeforces, LeetCode и CodeRun за один запуск либо опциональный диапазон Telegram.
- Ссылки с завершающим `/`, `www`, query-параметрами и Codeforces contest URL приводятся к одному каноническому виду до проверки дублей.
- Загрузка с сайтов использует только публичные HTTPS-адреса без переходов по перенаправлениям. Один запрос занимает не более 30 секунд. Ответы ограничены по размеру, число страниц ограничено на запуск. При HTTP 429 новые запросы к источнику откладываются до срока из `Retry-After`. При запрете доступа или проверке браузера Codeforces Reader не вызывается.
- LeetCode читается через GraphQL, CodeRun — через `__NEXT_DATA__` и открытые файлы условия, Codeforces может использовать Reader для публичной страницы без блока условия.
- Worker арендует job через `FOR UPDATE SKIP LOCKED`, продлевает lease и изолирует ошибки источников.
- Кандидаты отправляются в `tasks` идемпотентными batch-запросами; HTML и полные Telegram-сообщения в БД task-hunter не сохраняются.

## HTTP API

Сервис запускается через каркас `parker`: `GET /health`, `GET /ready` (готовность PostgreSQL), `GET /metrics` и middleware предоставляет parker. Сам сервис регистрирует только:

- `GET /v1/admin/collection-sources`
- `POST /v1/admin/collection-jobs` — ответ `202 Accepted`
- `GET /v1/admin/collection-jobs`
- `GET /v1/admin/collection-jobs/{id}`
- `POST /v1/admin/collection-jobs/{id}/acknowledge`

Все `/v1/admin/*` routes требуют gateway bearer token, `X-User-ID` и admin в `X-User-Roles`.

## Локальная проверка

Конфигурация — через env с префиксом `PARSER_` (бизнес-часть) и переменные parker (`DATABASE_URL`, `HTTP_ADDR`, `ENV`, `LOG_LEVEL`).

```bash
go run ./cmd/task-hunter migrate --dir migrations --dsn "$DATABASE_URL" up
go test ./...
go vet ./...
go run ./cmd/task-hunter
```

PostgreSQL component tests запускаются отдельно командой `COMPONENT_TEST_DSN='postgres://…' make test-component`. Они откатывают и повторно накатывают миграции, поэтому DSN должен указывать только на выделенную тестовую БД.

Основные настройки: `PARSER_TASKS_URL`, `PARSER_TASKS_TOKEN`, `PARSER_SECURITY_GATEWAYTOKEN` и `PARSER_TELEGRAM_ENABLED`. `PARSER_WEBSITE_CODEFORCESREADERURL` уже имеет публичное значение по умолчанию и не требует API-ключа. При включённом Telegram также требуются `PARSER_TELEGRAM_APIID`, `PARSER_TELEGRAM_APIHASH`, `PARSER_TELEGRAM_SESSIONPATH` и `PARSER_TELEGRAM_CHANNELS`.

Полный локальный стек запускается одной командой `make up` из репозитория `infra`. Telegram там по умолчанию выключен и не нужен для readiness; подключение MTProto описано в инфраструктурном README.

Для дополнительного Telegram-сбора используйте отдельную сборку и [инструкцию по входу](docs/telegram-session.md). Обычный локальный стек из `infra` собирает задачи с сайтов.

Открытые примеры ввода и ожидаемого вывода сохраняются. Скрытые judge-тесты и эталонные решения сайты не публикуют, поэтому сервис их не извлекает и не пытается обходить ограничения источников.

## Генерация Jet

Jet и инструмент `go tool jet` закреплены на `v2.15.0` в `go.mod`.
`make jet-db` запускает выделенную PostgreSQL 17 из `compose.jet.yaml`
на `127.0.0.1:55442` и применяет миграции сервиса. Имя пользователя и базы
совпадают: `task_hunter_jet_test`. Для этой локальной базы пароль не требуется.

```bash
make jet-db
# Передайте DSN выделенной базы через JET_DATABASE_DSN.
make jet-generate
make jet-check
```

`make jet-generate` использует live-схему `JET_SCHEMA` (по умолчанию `public`)
и обновляет `internal/adapter/postgres/generated` или каталог из `JET_OUTPUT_DIR`.
Путь к пакетам `model` и `table` одинаков для разных имён БД. Goose ведёт
версию миграций отдельно. Изменения схемы требуют регенерации моделей.
`make codegen` остаётся alias для генерации.

Генератор сначала создаёт файлы во временном каталоге, проверяет наличие таблиц
сервиса и только после этого заменяет модели. Целевой каталог должен быть
пустым или содержать только сгенерированные файлы Jet. `make jet-check`
сравнивает артефакт со свежей генерацией и сообщает о дрейфе без записи в
целевой каталог. CI проверяет дрейф на PostgreSQL 17.

Запросы очереди используют типизированные столбцы Jet и выполняются через pgx
с текущим `search_path`. Для SQL-выражений сохранены фиксированные литералы
статусов и триггера, чтобы PostgreSQL мог выбирать частичные индексы, и
`clock_timestamp() + make_interval(secs => ...)` с параметром в секундах,
чтобы сохранить точность аренды. Для функций PostgreSQL `clock_timestamp`,
`hashtext` и `pg_try_advisory_xact_lock` используется `jet.Func`.

Общий порядок обновления моделей описан в
[конвенции Jet](https://github.com/overmindv/docs/blob/main/architecture/jet-generation.md).

## Проверка парсеров источников

Обычные тесты сверяют результат с версиями страниц и сообщений из
`internal/parser/source/*/testdata`. В `/metrics/parser` счётчики
`task_hunter_parser_batches_total` и `task_hunter_parser_fields_total`
показывают результаты загрузки и наличие каждого поля по сайту. Доля пустых
полей считается как прирост серии `state="missing"`, делённый на суммарный
прирост по этому полю. При пустых заголовках и условиях, пустой выдаче
частичной выдаче или ошибке загрузки сервис пишет предупреждение с именем источника и счётчиками.

Отдельная проверка обращается к одной контрольной задаче каждого сайта по
очереди. Она отмечает пустые поля, изменения в заголовках и изменение
первого ответа контрольной задачи LeetCode без вывода текста задачи. Запускайте её вручную, когда сайт доступен:

```bash
RUN_LIVE_WEBSITE_TESTS=1 go test -count=1 -timeout=45s ./internal/collection -run '^TestLiveWebsiteExamples$' -v
```
