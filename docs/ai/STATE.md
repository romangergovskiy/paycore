# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `96c5c8f25e43a129aa6813d8d1414ab6d50cb60c` |
| `last_confirmed_main_at` | `2026-12-15T07:48:57Z` (README revert) |
| `current_stage` | G — checkout |
| `last_completed_stage` | F — merchants and API keys ([PR #57](https://github.com/romangergovskiy/paycore/pull/57) MERGED) |
| `open_prs` | [#61](https://github.com/romangergovskiy/paycore/pull/61) Stage G draft |
| `unfinished_work` | Stage G draft implements payment creation, checkout token replay, buyer confirmation with HOLD_PLACE, full capture, cancellation/void, bounded checkout/hold expiration, and authenticated HTTP. Merchant cancellation handles elapsed deadlines before the scheduler and after lock waits. Check the latest PR review and CI before merge. |
| `blockers` | Q-13b blocks Stage H refunds. |
| `next_task` | Continue `feat/stage-g-checkout`: verify and independently review Stage G; financial merge requires human approval. The recurring worker is Stage J. |
| `user_allowed_next` | `true` for Stage G |
| `status` | `review` |
| `lock` | branch=`feat/stage-g-checkout`, pr=61, retry_count=3, started_at=2026-12-15, user_resumed=2026-12-24 |
| `last_check_date` | `2026-12-24` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/49491398529 (`headSha` = `96c5c8f25e43a129aa6813d8d1414ab6d50cb60c`) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Stage C: opt-in customer RUB top-ups via `POST /api/v1/simulator/topups`, with the existing ledger gateway, UTC daily and single-operation limits, and transactional outbox.
- Stage D: versioned tariffs, integer fee calculation, and the outgoing UTC daily counter.

- Stage E: synchronous customer transfers between own accounts and to other customers. Participant-scoped history, integer fees, daily outgoing quota and transactional posting.
- Stage F: atomic merchant onboarding with OWNER membership, MERCHANT app role, RUB settlement account, TEST API-key issue/revocation, resource-scoped membership checks, and transactional outbox events ([PR #57](https://github.com/romangergovskiy/paycore/pull/57)). Main CI: https://github.com/romangergovskiy/paycore/actions/runs/49073694402 (`headSha` = `5be31a5c589bb904526f02dc803b2f66a1170d54`).

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
