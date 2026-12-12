# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `23f76d4d0a4af80786e699dd2f9ce31b828abff4` |
| `last_confirmed_main_at` | `2026-12-12T05:11:35Z` (merge of [PR #53](https://github.com/romangergovskiy/paycore/pull/53)) |
| `current_stage` | D — fees and outgoing limits |
| `last_completed_stage` | C — simulator ([PR #52](https://github.com/romangergovskiy/paycore/pull/52)) |
| `open_prs` | [#50](https://github.com/romangergovskiy/paycore/pull/50) automation hardening; [#54](https://github.com/romangergovskiy/paycore/pull/54) Stage D fees and outgoing quota |
| `unfinished_work` | Stage D fee calculation and `DAILY_OUTGOING` |
| `blockers` | None |
| `next_task` | Verify the Stage D PR against [ROADMAP.md](ROADMAP.md) |
| `user_allowed_next` | `true` for Stage D |
| `status` | `review` |
| `lock` | branch=`feat/stage-d-fees-limits`, pr=54, retry_count=0, started_at=2026-12-12 |
| `last_check_date` | `2026-12-12` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/48934863361 (merge SHA above) |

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
