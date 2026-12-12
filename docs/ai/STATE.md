# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `2c46f54d0c2bab95a4762f0ebcee3f15f449c090` |
| `last_confirmed_main_at` | `2026-12-12T05:22:07Z` (merge of [PR #54](https://github.com/romangergovskiy/paycore/pull/54)) |
| `current_stage` | E — transfers |
| `last_completed_stage` | D — fees and outgoing limits ([PR #54](https://github.com/romangergovskiy/paycore/pull/54)) |
| `open_prs` | [#55](https://github.com/romangergovskiy/paycore/pull/55) Stage E transfers |
| `unfinished_work` | Stage E own-account and P2P transfers |
| `blockers` | None |
| `next_task` | Verify Stage E against the roadmap and main checks |
| `user_allowed_next` | `true` for Stage E |
| `status` | `review` |
| `lock` | branch=`feat/stage-e-transfers`, pr=55, retry_count=1, started_at=2026-12-13 |
| `last_check_date` | `2026-12-13` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/48935826581 (merge SHA above) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Stage C: opt-in customer RUB top-ups via `POST /api/v1/simulator/topups`, with the existing ledger gateway, UTC daily and single-operation limits, and transactional outbox.
- Stage D: versioned tariffs, integer fee calculation, and the outgoing UTC daily counter.

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
