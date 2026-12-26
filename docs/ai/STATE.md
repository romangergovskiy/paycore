# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `406977452bd4a05fcd7e44e0469666bcc252dd0a` |
| `last_confirmed_main_at` | `2026-12-26T11:48:33Z` (PR #63 merged) |
| `current_stage` | I — payouts |
| `last_completed_stage` | H — refunds ([PR #63](https://github.com/romangergovskiy/paycore/pull/63) MERGED) |
| `open_prs` | [#64](https://github.com/romangergovskiy/paycore/pull/64) — synchronous merchant payouts |
| `unfinished_work` | Stage I implementation is in PR #64. Verify the current head and financial merge approval. |
| `blockers` | none |
| `next_task` | Complete Stage I review and main CI confirmation. Stage J requires separate authorization. |
| `user_allowed_next` | `true` for Stage I |
| `status` | review |
| `lock` | branch=`feat/stage-i-payouts`, pr=64, retry_count=0, started_at=2026-12-26 |
| `last_check_date` | `2026-12-26` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/51943362727 |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Stage C: opt-in customer RUB top-ups via `POST /api/v1/simulator/topups`, with the existing ledger gateway, UTC daily and single-operation limits, and transactional outbox.
- Stage D: versioned tariffs, integer fee calculation, and the outgoing UTC daily counter.

- Stage E: synchronous customer transfers between own accounts and to other customers. Participant-scoped history, integer fees, daily outgoing quota and transactional posting.
- Stage F: atomic merchant onboarding with OWNER membership, MERCHANT app role, RUB settlement account, TEST API-key issue/revocation, resource-scoped membership checks, and transactional outbox events ([PR #57](https://github.com/romangergovskiy/paycore/pull/57)). Main CI: https://github.com/romangergovskiy/paycore/actions/runs/49073694402 (`headSha` = `5be31a5c589bb904526f02dc803b2f66a1170d54`).

- Stage G: checkout payment creation, token replay, buyer confirmation with HOLD_PLACE, full capture, cancellation/void, bounded checkout/hold expiration, and authenticated HTTP ([PR #61](https://github.com/romangergovskiy/paycore/pull/61)). Main CI: https://github.com/romangergovskiy/paycore/actions/runs/51578882716 (`headSha` = `77c5f7f20b58408ae2c1246e5318854e85672a98`).
- Stage H: full and partial refunds, merchant scope, locked balances, stored failures and Q-13b ([PR #63](https://github.com/romangergovskiy/paycore/pull/63)).

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
