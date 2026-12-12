# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `b93ba9855ffa808c2b9fc2279b2fb286d46281a1` |
| `last_confirmed_main_at` | `2026-12-12T04:55:29Z` (merge of [PR #52](https://github.com/romangergovskiy/paycore/pull/52)) |
| `current_stage` | D — fees and outgoing limits, pending approval |
| `last_completed_stage` | C — simulator ([PR #52](https://github.com/romangergovskiy/paycore/pull/52)) |
| `open_prs` | [#50](https://github.com/romangergovskiy/paycore/pull/50) automation hardening, at the time of this snapshot |
| `unfinished_work` | Stage D fee calculation and `DAILY_OUTGOING` |
| `blockers` | Stage D awaits user authorization |
| `next_task` | After authorization, implement Stage D per [ROADMAP.md](ROADMAP.md) |
| `user_allowed_next` | `false` for Stage D |
| `status` | `idle` |
| `lock` | `null` |
| `last_check_date` | `2026-12-12` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/48933391367 (merge SHA above) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Stage C: opt-in customer RUB top-ups via `POST /api/v1/simulator/topups`, with the existing ledger gateway, UTC daily and single-operation limits, and transactional outbox.

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
