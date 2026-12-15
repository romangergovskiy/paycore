<p align="center">
  <img src="assets/paycore-cover.jpg" alt="PayCore ledger illustration" width="100%" />
</p>

<h1 align="center">PayCore</h1>

<p align="center">
  <strong>A Go payment-backend demo focused on ledger correctness, transactional APIs, and safe retries.</strong>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.24%2B-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.24+" />
  <img src="https://img.shields.io/badge/PostgreSQL-16-4169E1?style=flat-square&logo=postgresql&logoColor=white" alt="PostgreSQL 16" />
  <img src="https://img.shields.io/badge/Docker-test%20environment-2496ED?style=flat-square&logo=docker&logoColor=white" alt="Docker test environment" />
  <img src="https://img.shields.io/badge/Status-Work%20in%20progress-8B949E?style=flat-square" alt="Work in progress" />
</p>

> **Scope** — PayCore is an educational project. It uses virtual funds and does not claim production banking or PCI DSS compliance.

## Overview

PayCore is a modular Go backend for exploring the core mechanics behind a payment service. The current implementation includes identity and sessions, customer and admin account APIs, transfers, virtual top-ups, and merchant onboarding with TEST API keys.

The project focuses on practical backend problems such as representing money safely, keeping related database changes atomic, and making retries predictable.

## Capabilities

| Area | Implemented functionality |
| --- | --- |
| Identity | Registration, login, refresh and logout, session management, password hashing, and signed access tokens |
| Accounts | Customer account creation and reads, plus admin block, unblock, and close operations |
| Ledger and money | Explicit currency and integer minor units with no floating-point amounts |
| Transfers | Transfers between a customer's accounts or to another customer, with fees, quotas, and request idempotency |
| Merchants | Merchant onboarding, owner membership, RUB settlement account, and TEST API-key issue and revocation |
| Simulator | Optional virtual RUB top-ups with per-request and daily limits |
| Reliability | Idempotency records, transactional outbox and inbox, and database-backed workflows |
| Statements | Keyset pagination with an opaque AES-256-GCM cursor |
| Runtime | Liveness and readiness endpoints, graceful shutdown, and database migrations |

## Architecture

PayCore is a modular monolith. HTTP handlers call application workflows, domain packages hold business rules, and PostgreSQL adapters perform persistence through explicit transaction boundaries.

```mermaid
flowchart LR
    Client[HTTP client] --> API[HTTP API]
    API --> Identity[Identity and access control]
    API --> Accounts[Account workflows]
    API --> Transfers[Transfer workflows]
    API --> Merchants[Merchant workflows]
    Accounts --> Tx[PostgreSQL transaction]
    Transfers --> Tx
    Merchants --> Tx
    Tx --> Ledger[Ledger and account data]
    Tx --> Events[Idempotency, outbox, inbox]
```

Account changes, history, audit information, and outbox events are persisted together. Idempotency keys protect supported commands from duplicate execution when a request is retried. Amounts use integer minor units and an explicit currency.

## Run locally

### Requirements

- Go 1.24 or newer
- PostgreSQL 16
- Docker for integration tests

### Configure and start

```sh
cp .env.example .env
```

Set the required secrets in `.env`. Use at least 32 bytes for the JWT secret. `PAYCORE_ACCOUNTS_CURSOR_SECRET` must be the standard Base64 encoding of exactly 32 random bytes. Generate it with:

```sh
openssl rand -base64 32
```

Initialize database roles and apply migrations:

```sh
make migrate-bootstrap
make migrate-up
make migrate-status
```

Start the API and run the project checks:

```sh
make run
make check
```

The liveness endpoint is available at `http://localhost:8080/livez`. Readiness is available at `http://localhost:8080/readyz`.

### Try virtual top-ups

After migrations, enable the simulator in `.env`:

```env
PAYCORE_SIMULATOR_ENABLED=true
```

Top-ups use virtual money and are intended for local demos and testing.

## API overview

| Capability | Routes |
| --- | --- |
| Authentication | `POST /api/v1/auth/register`<br>`POST /api/v1/auth/login`<br>`POST /api/v1/auth/refresh`<br>`POST /api/v1/auth/logout`<br>`GET /api/v1/auth/me`<br>`GET /api/v1/auth/sessions` |
| Customer accounts | `POST /api/v1/accounts`<br>`GET /api/v1/accounts`<br>`GET /api/v1/accounts/{id}`<br>`GET /api/v1/accounts/{id}/balance`<br>`GET /api/v1/accounts/{id}/statement` |
| Account administration | `POST /api/v1/admin/accounts/{id}/block`<br>`POST /api/v1/admin/accounts/{id}/unblock`<br>`POST /api/v1/admin/accounts/{id}/close` |
| Transfers | `POST /api/v1/transfers`<br>`GET /api/v1/transfers`<br>`GET /api/v1/transfers/{id}` |
| Merchants | `POST /api/v1/merchants`<br>`GET /api/v1/merchants/me`<br>`POST /api/v1/merchants/api-keys`<br>`POST /api/v1/merchants/api-keys/{id}/revoke` |
| Simulator | `POST /api/v1/simulator/topups` when enabled |

Mutating requests use an `Idempotency-Key`. Protected endpoints require a bearer token and the appropriate role.

## Tests

`make check` runs formatting, static checks when installed, and the test suite with the race detector. Integration tests use PostgreSQL 16 through Testcontainers and require Docker.

## Current limits

This repository is under active development. Funds are virtual. Card processing, checkout and capture, refunds, a background worker, and webhooks are not implemented. The project is not intended for production use.

## Documentation

- [Project specification](docs/PROJECT_SPEC.md)
- [Architecture decisions and financial model](docs/architecture/README.md)
- [Database design](docs/database/README.md)
- [Current project state](docs/ai/STATE.md)
- [Roadmap](docs/ai/ROADMAP.md)

## Repository map

```text
cmd/api/                    HTTP server
cmd/migrate/                database bootstrap and migrations
internal/accounts/          account workflows and HTTP transport
internal/ledger/            ledger domain
internal/platform/postgres/ persistence, auth, idempotency, outbox and inbox
internal/merchants/         merchant onboarding and API-key workflows
internal/transfers/         account transfer workflows
pkg/money/                  integer minor-unit amounts and currency
migrations/                 PostgreSQL schema changes
docs/                       specifications and design notes
```
