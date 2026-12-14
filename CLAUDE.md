# ccstore

Go server + CLI that syncs `~/.claude` (memory, settings, skills, plans, transcripts) across machines
through Postgres. Open source, MIT. Design: `docs/design.md`. User-facing docs: `README.md`.

## Layout
- `cmd/ccstore/` — single binary: `server`, `admin`, `login`, `sync/push/pull/status`, `project`, `hooks`.
- `internal/db/` — pgx; embedded migrations in `migrations/NNNN_*.sql` (append new files, never edit applied ones). RLS policies live there.
- `internal/server/` — net/http API (Go 1.22 routing). Every data op goes through `DB.AsUser` (role `ccstore_app` + `app.user_id`).
- `internal/client/` — config, glob/path mapping, home rewrite, merge, sync engine, hooks, detach.
- `e2e/` — two simulated machines + RLS isolation against a real Postgres.
- `deploy/` — docker-compose (postgres:17 + server).

## Build / test (run in the `ccstore` tmux session)
- Go lives in `~/.local/go/bin` on dune (not on the default PATH).
- `make db-up` (throwaway Postgres on 127.0.0.1:55432), `make test-db`, `make build`.
- e2e tests DROP all ccstore tables in the test DB: never point `CCSTORE_TEST_DATABASE_URL` at a real one.

## Rules
- Anything that changes on-disk sync behaviour needs an e2e case.
- Hooks must never print to stdout or exit non-zero (SessionStart stdout enters Claude's context).
- Never sync `.credentials.json` / `settings.local.json`; keep them in `DefaultExclude`.
- Commits: end the message with the `Co-Authored-By:` attribution line (user decision 2026-12-14). Branch `main`, remote `github.com/umer-a-khaliq/ccstore` (public, SHA-256 object format: clones need git >= 2.42).
