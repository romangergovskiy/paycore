# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `1c4fc260c51366aecb1dbbd50e1900e8ce13ee00` |
| `last_confirmed_main_at` | `2026-12-13T04:51:14Z` (merge of [PR #56](https://github.com/romangergovskiy/paycore/pull/56)) |
| `current_stage` | F — merchants and API keys |
| `last_completed_stage` | E — transfers ([PR #55](https://github.com/romangergovskiy/paycore/pull/55)) |
| `open_prs` | [#57](https://github.com/romangergovskiy/paycore/pull/57) Stage F merchants and TEST API keys |
| `unfinished_work` | Stage F implementation awaits independent review and CI |
| `blockers` | None |
| `next_task` | Review and verify [PR #57](https://github.com/romangergovskiy/paycore/pull/57), then resolve findings before merge |
| `user_allowed_next` | `true` for Stage F (user resumed on 2026-12-13) |
| `status` | `review` |
| `lock` | branch=`feat/stage-f-merchants-api-keys`, pr=57, retry_count=2, started_at=2026-12-13 |
| `last_check_date` | `2026-12-13` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/49068681766 (merge SHA above) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Stage C: opt-in customer RUB top-ups via `POST /api/v1/simulator/topups`, with the existing ledger gateway, UTC daily and single-operation limits, and transactional outbox.
- Stage D: versioned tariffs, integer fee calculation, and the outgoing UTC daily counter.

- Stage E: synchronous customer transfers between own accounts and to other customers. Participant-scoped history, integer fees, daily outgoing quota and transactional posting.

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
