# STATE — confirmed GitHub / git facts only

Do not fill this file from chat. Re-query `git fetch origin main` and `gh` before editing. After a successful merge, a slice is done only when `origin/main` SHA and CI on that SHA are confirmed here.

## Snapshot

| Field | Value |
|---|---|
| `last_confirmed_main_sha` | `45a70f3d1ef8ec0a6d2977e5d62aeaa28012e369` |
| `last_confirmed_main_at` | `2026-12-12T04:21:20Z` (merge of [PR #51](https://github.com/romangergovskiy/paycore/pull/51)) |
| `current_stage` | C — simulator |
| `last_completed_stage` | Stage B ([PR #51](https://github.com/romangergovskiy/paycore/pull/51)), including B-GET ([PR #46](https://github.com/romangergovskiy/paycore/pull/46)); Stage A ([PR #45](https://github.com/romangergovskiy/paycore/pull/45)) |
| `open_prs` | [#50](https://github.com/romangergovskiy/paycore/pull/50) automation hardening; [#52](https://github.com/romangergovskiy/paycore/pull/52) Stage C simulator |
| `unfinished_work` | Stage C test top-ups |
| `blockers` | None |
| `next_task` | Review and verify the Stage C PR |
| `user_allowed_next` | `true` for Stage C |
| `status` | `review` |
| `lock` | branch=`feat/stage-c-simulator`, pr=52, retry_count=0, started_at=2026-12-12 |
| `last_check_date` | `2026-12-12` |
| `ci_on_main` | success — https://github.com/romangergovskiy/paycore/actions/runs/48930262654 (merge SHA above) |

## What is on `main` (code facts)

- Identity/Auth HTTP, `migrate bootstrap-admin`, identity Admin API.
- Stage A: `migrations/00007_platform_idempotency_outbox.sql`, `internal/platform/{idempotency,outbox,inbox}` + postgres adapters.
- Stage B: customer account reads and opening, admin account status writes, and append-only audit.
- Agent memory docs from PR #47: `AGENTS.md`, `docs/ai/*`, `.cursor/environment.json`.
- Ledger gateway and Accounts **application** Open/status exist; no monetary HTTP. Stage C not started.

## How to refresh

```sh
git fetch origin main
git rev-parse origin/main
gh pr list --state open --json number,title,url,headRefName
gh run list --branch main --limit 1 --json conclusion,status,headSha,url
```

If `origin/main` ≠ `last_confirmed_main_sha`, update this file from those commands. Do not copy Context-store notes.
