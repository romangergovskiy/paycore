# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `85e5fe07d93482980e66d4d65a0471efb42904e3` |
| `last_confirmed_main_at` | `2026-11-23T05:51:26Z` (merge of [PR #47](https://github.com/romangergovskiy/paycore/pull/47)) |
| `current_stage` | `B-remainder` |
| `last_completed_stage` | Stage A ([PR #45](https://github.com/romangergovskiy/paycore/pull/45) MERGED `2026-11-20T06:19:29Z`) + Stage B-GET ([PR #46](https://github.com/romangergovskiy/paycore/pull/46) MERGED `2026-11-20T07:35:16Z`). Docs memory files ([PR #47](https://github.com/romangergovskiy/paycore/pull/47) MERGED `2026-11-23T05:51:26Z`, merge commit `85e5fe07d93482980e66d4d65a0471efb42904e3`) — not a product stage. |
| `open_prs` | [#48](https://github.com/romangergovskiy/paycore/pull/48) STATE refresh, [#49](https://github.com/romangergovskiy/paycore/pull/49) automation loop, [#50](https://github.com/romangergovskiy/paycore/pull/50) automation hardening; [#51](https://github.com/romangergovskiy/paycore/pull/51) Stage B account HTTP draft |
| `unfinished_work` | Stage B account opening, admin status and audit await review and merge. Then Stage C `SIM_TOPUP` (**not started**; not allowed). |
| `blockers` | [Q-12](../architecture/open-questions.md#q-12) blocks Stage C seed amounts. |
| `next_task` | Verify Stage B account opening and admin status routes on the branch. Open uses the decisions recorded in [Q-13a](../architecture/open-questions.md#q-13a) and [Q-30](../architecture/open-questions.md#q-30). **Do not start Stage C.** |
| `user_allowed_next` | `true` for the specified Stage B work |
| `status` | `review` |
| `lock` | branch=`feat/stage-b-complete-accounts-http`, pr=51, retry_count=0, started_at=2026-12-07 |
| `last_check_date` | `2026-12-07` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/45120378724 (`headSha` = `85e5fe07d93482980e66d4d65a0471efb42904e3`) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B-GET: `GET /api/v1/accounts`, `/{id}`, `/{id}/balance`, `/{id}/statement` (Bearer + CUSTOMER). No `POST /api/v1/accounts`.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Ledger gateway and Accounts **application** Open/status exist; no monetary HTTP. Stage C not started.

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes. Do not start Stage C.
