# ccstore

Sync Claude Code's state (memory, settings, `CLAUDE.md`, skills, plans, conversation history)
across your machines through a small self-hosted server backed by Postgres, with no git repo, no
pull requests and no cloud bucket. Stores are isolated per user today and per team later (see
[Roadmap](#roadmap)).

```
 PC 1 (~/.claude) ──┐                         ┌── PC 2 (~/.claude)
   hooks: pull on   │   HTTPS / Tailscale     │   hooks: pull on
   session start,   ├──► ccstore server ◄─────┤   session start,
   push on stop     │    (Go)  └─ Postgres    │   push on stop
```

Claude Code keeps reading plain files. ccstore copies them to and from the database around each
session, so Claude Code itself needs no changes.

## What syncs

| Path under `~/.claude` | How |
|---|---|
| `CLAUDE*.md`, `settings.json`, `keybindings.json` | whole file, versioned |
| `skills/`, `agents/`, `commands/`, `output-styles/`, `plans/` | whole file, versioned |
| `projects/<project>/memory/` (auto-memory) | whole file, versioned |
| `projects/<project>/<session>.jsonl` (transcripts) | append-only, line by line |
| `history.jsonl` (prompt history) | whole file, merged by line union |

These never leave the machine: `.credentials.json`, `settings.local.json`, `skills/synced/`
(managed by claude.ai), `.env*`, `*.pem`, `*.key`, `.git/`, `node_modules/`.
Change the defaults with `include`, `exclude` and `machine_scoped` in the client config.

**Paths that differ between machines** are handled in two ways:
- Your home directory is replaced by a token in synced text, and the token is expanded on the
  other side (`/home/me` becomes `/Users/me`).
- Project folders under your home directory meet automatically (`~/x` on both machines). Other
  folders can be linked by hand:
  `ccstore project link lightup C:\code\lightup` on Windows, and
  `ccstore project link lightup /code/lightup` on Linux.

**Conflicts.** Every file carries a version, and writes are compare-and-set.
- A file changed on only one side moves to the other.
- A file changed on both sides is merged:
  - `*.json` is merged key by key against the last synced version, and the local side wins a key
    both sides changed.
  - `*.jsonl` is merged as a union of lines.
  - Anything else keeps the server copy and saves yours beside it as
    `NAME.conflict-<machine>-<time>.ext`. Nothing is dropped.
- Transcripts only ever grow. If the same conversation gained different lines on two machines,
  the server keeps the first. The second machine's copy is uploaded as a new forked conversation,
  with its own session id, so both histories survive.

## One writer at a time (leases)

Anyone can *read* any synced conversation or file. *Writing* is guarded by **leases**: locks that
expire on their own, held on the server and named after the machine and Claude Code session that
holds them. Leases are taken by the hooks:

| When | What happens |
|---|---|
| Prompt submitted | The session claims the conversation (1 h lease, renewed on every prompt, edit and response). If another machine holds it, the prompt is refused with who has it and how to fork. If the server has newer lines than the session loaded, the prompt is refused with `ccstore pull && claude --resume <id>`. |
| Before Claude edits a synced file | The session takes a 2-minute lease on that file (another session gets "being edited by …"). Read before write: if the server's copy is newer, it is pulled and the edit refused once, so Claude re-reads it. |
| After the edit | The file is uploaded at once and its lease released. |
| Session ends | Final push, then all of the session's leases are released. |

This applies to one person too: two sessions on one PC lock each other out of the same file.
Leases **fail open**: if the server can't be reached, work continues (hooks then skip the server
for 60 s) and conflicts are resolved at the next sync. A lease left by a crashed session expires
by itself, or `ccstore lease break session <id>` frees it. `ccstore lease list` shows who is working
on what.

## Quick start

**Server** (any Linux box with Docker, e.g. one on your tailnet):

```bash
cd deploy && cp .env.example .env    # set POSTGRES_PASSWORD and CCSTORE_BIND
docker compose up -d --build
docker compose exec server ccstore admin user add me
docker compose exec server ccstore admin token create --user me --machine laptop
```

**Each machine:**

```bash
go install github.com/umer-a-khaliq/ccstore/cmd/ccstore@latest   # or download a release
ccstore login --server http://myserver:8080 --token ccs_...
ccstore status          # dry run: what would move
ccstore sync            # first sync
ccstore hooks install   # see "One writer at a time" below
```

Hooks log to `~/.config/ccstore/ccstore.log`. They never print to Claude's context, block only to
protect a conversation or file another session is writing, and fail open when the server is down.

## Commands

```
ccstore login --server URL --token TOKEN [--machine NAME]
ccstore status | sync | push | pull   [--hook] [--background] [--timeout 60s]
ccstore project list | link ID PATH | unlink ID
ccstore hooks install | uninstall
ccstore hook EVENT                               (run by Claude Code; JSON on stdin)
ccstore lease list | break KIND KEY
ccstore server [--listen :8080]                  (CCSTORE_DATABASE_URL)
ccstore admin user add NAME
ccstore admin token create --user NAME --machine NAME | list | revoke ID
```

## Security model

- Each machine has its own bearer token. The server stores only a SHA-256 hash of it, and tokens
  can be revoked.
- Every request runs inside Postgres as a restricted role with **row-level security**, keyed on
  store membership. A bug in the HTTP layer still cannot read or write another store.
- Data is stored **unencrypted** in Postgres. Transcripts can contain anything you showed Claude.
  Run the server somewhere you trust, keep it off the public internet (Tailscale, WireGuard, or
  `tailscale serve` for TLS), and back up the database volume.

## Roadmap

- **Team stores:** shared stores (`finance`, `dev`, `marketing`) with reader/writer/admin
  members. The schema, roles and RLS policies are already in place, and what remains is admin
  commands and client support for more than one store.
- **MCP server mode** (`ccstore mcp`): search, read and write team memory live from Claude,
  without materialising it into every member's `~/.claude`.
- Line-level 3-way merge for Markdown, per-store encryption at rest, release binaries.

## Development

```bash
make db-up      # throwaway Postgres on 127.0.0.1:55432
make test-db    # unit + end-to-end tests (two simulated machines, RLS isolation)
make build
```

See [docs/design.md](docs/design.md) for the data model and sync algorithm.

## Prior art

These projects shaped the design: [tawanorg/claude-sync](https://github.com/tawanorg/claude-sync),
[perfectra1n/claude-code-sync](https://github.com/perfectra1n/claude-code-sync),
[Cha1000000/claude-code-sync](https://github.com/Cha1000000/claude-code-sync) (file sync over
buckets or git), and [team-memory](https://github.com/team-memory/team-memory) (team-scoped memory
over MCP on Postgres). ccstore is not affiliated with Anthropic.

## License

MIT
