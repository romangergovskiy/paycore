# PayCore

Демонстрационная платёжная инфраструктура с double-entry ledger: Go, PostgreSQL, модульный монолит. Деньги виртуальные, соответствие PCI DSS и банковским требованиям не заявляется.

Статус: **этап E (переводы)**. Identity/Auth HTTP, bootstrap ADMIN, Admin API пользователей, HTTP-идемпотентность и outbox/inbox есть. Клиент открывает и читает свои счета под Bearer с ролью CUSTOMER. Администратор может блокировать, разблокировать и закрывать счета. Для демонстрации доступно пополнение своего счёта виртуальными рублями. Payments, `cmd/worker` и webhooks ещё нет.

## Документация

- [docs/PROJECT_SPEC.md](docs/PROJECT_SPEC.md) — техническое задание.
- [docs/architecture/](docs/architecture/README.md) — решения, финансовая модель, потоки денег, план тестирования.
- [docs/database/](docs/database/README.md) — схема, целостность, конкурентный доступ.
- [AGENTS.md](AGENTS.md) — инструкции для coding agents; факты GitHub — [docs/ai/STATE.md](docs/ai/STATE.md); этапы A–N — [docs/ai/ROADMAP.md](docs/ai/ROADMAP.md).

## Запуск

Нужен Go 1.24+. Для интеграционных тестов — Docker (PostgreSQL 16 в testcontainers).

```sh
cp .env.example .env   # JWT ≥32 байт; PAYCORE_ACCOUNTS_CURSOR_SECRET — standard Base64 ровно 32 байт (openssl rand -base64 32)
make run               # http://localhost:8080/livez
make check             # gofmt, go vet, staticcheck (если установлен), тесты с -race
```

Первый запуск с БД (роли, затем миграции):

```sh
make migrate-bootstrap
make migrate-up
make migrate-status
```

Откат одной миграции: `make migrate-down`. Для финансовых таблиц down-миграций не будет.

| Путь | Назначение |
|---|---|
| `GET /livez` | Процесс жив; зависимости не проверяет |
| `GET /readyz` | Готов принимать трафик; `503` при остановке или если БД недоступна |
| `POST /api/v1/auth/register\|login\|refresh\|logout` | Identity/Auth |
| `GET /api/v1/auth/me`, `GET /api/v1/auth/sessions` | Self-service |
| `POST /api/v1/accounts` | Открыть свой счёт (Bearer, CUSTOMER) |
| `GET /api/v1/accounts` | Список своих счетов (Bearer, CUSTOMER) |
| `GET /api/v1/accounts/{id}` | Свой счёт |
| `GET /api/v1/accounts/{id}/balance` | Баланс (int64 минорные единицы) |
| `GET /api/v1/accounts/{id}/statement` | Выписка (keyset, AES-256-GCM opaque `cursor`) |
| `POST /api/v1/admin/accounts/{id}/block` | Заблокировать активный счёт (Bearer, ADMIN) |
| `POST /api/v1/admin/accounts/{id}/unblock` | Разблокировать счёт (Bearer, ADMIN) |
| `POST /api/v1/admin/accounts/{id}/close` | Закрыть счёт с нулевым доступным и зарезервированным остатком (Bearer, ADMIN) |

Для изменения статуса передайте заголовок `Idempotency-Key` и JSON `{"reason":"причина изменения"}`. Повтор с тем же ключом и запросом возвращает сохранённый результат. После истечения окна повтор успешного действия отклоняется с `409`. Изменение счёта, история, аудит и событие outbox записываются вместе.

Для открытия счёта передайте свой `Idempotency-Key` и JSON `{"purpose":"MAIN","currency":"RUB","name":"Основной"}`. Доступны `MAIN` и `SAVINGS`, имя необязательно. API возвращает `201` и номер с префиксом `PC`. Ключ привязан к владельцу: после удаления сохранённого ответа повтор получит `409` вместо создания второго счёта. [Формат номера](docs/architecture/open-questions.md#q-13a) · [Валюта MVP](docs/architecture/open-questions.md#q-30)

Для демо после миграций установите `PAYCORE_SIMULATOR_ENABLED=true`. Вызовите `POST /api/v1/simulator/topups` с Bearer-токеном клиента, `Idempotency-Key` и JSON `{"account_id":"<UUID своего счёта>","amount":10000,"currency":"RUB"}`. Сумма указана в копейках. Успех возвращает `201`, превышение лимита возвращает `422 LIMIT_EXCEEDED`. Один пользователь может пополнить свои счета суммарно на 100 000 ₽ за сутки UTC при максимуме 50 000 ₽ за запрос. [Q-12](docs/architecture/open-questions.md#q-12)


Перевод создаётся через `POST /api/v1/transfers` с Bearer-токеном клиента, `Idempotency-Key` и JSON `{"sender_account_id":"<UUID своего счёта>","receiver_account_id":"<UUID счёта получателя>","amount":10000,"currency":"RUB"}`. Сумма указана в копейках. Между своими счетами комиссия нулевая. При переводе другому клиенту комиссия списывается сверх суммы, а суточный лимит учитывает основную сумму. История доступна по `GET /api/v1/transfers?limit=50`; следующий запрос принимает `before` из `next_before`. Отдельный перевод доступен по `GET /api/v1/transfers/{id}`.


Коды выхода: `0` — штатная остановка (SIGINT/SIGTERM), `1` — ошибка работы, `2` — неверная конфигурация.

## Структура

```text
cmd/api/                  HTTP API
cmd/migrate/              bootstrap ролей и Goose
internal/app/             сборка зависимостей и жизненный цикл
pkg/money/                суммы в минорных единицах (int64 + валюта, без float)
internal/accounts/        домен, use case, Unit of Work и HTTP счетов (domain/application без pgx/HTTP)
internal/ledger/          доменный контракт Poster, Validate, Open/Lock (без pgx/HTTP)
internal/platform/
  config/                 PAYCORE_* из окружения
  logging/                log/slog
  apperror/               ошибки приложения и JSON-формат ошибок API
  httpserver/             HTTP-сервер, middleware, health
  postgres/               пул pgx, bootstrap, миграции, ledger, accounts Store и UoW, auth, идемпотентность, outbox, inbox, retry Tx
  authcrypto/             Argon2id, JWT HS256, opaque refresh, UTC clock
  idempotency/            HTTP-ключ (D-07), без pgx
  outbox/                 контракт outbox (D-23), без pgx
  inbox/                  контракт inbox, без pgx
migrations/               SQL Goose (platform, accounts, ledger, функции, auth, idempotency/outbox/inbox)
docs/                     проектная документация
```

Бизнес-модули появятся в `internal/<модуль>/{domain,application,infrastructure,transport}` (ТЗ §3.2) вместе с их функциональностью.
