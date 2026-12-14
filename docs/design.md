# ccstore design

## Data model

A **store** is the isolation unit. Each user gets a `personal:<name>` store, and team stores
(v2) use the same tables. **members** link users to stores with a role (`reader`, `writer`,
`admin`). All data rows carry `store_id`.

| Table | Purpose |
|---|---|
| `users`, `tokens` | identity; one hashed bearer token per machine |
| `stores`, `members` | isolation unit and who can read or write it |
| `files` | current version of each synced file, keyed by `(store, path, scope)` |
| `file_versions` | the last 20 versions per file, used as the base for 3-way merges |
| `transcripts`, `transcript_lines` | append-only session JSONL, one row per line with its SHA-256 |
| `projects` | per-machine mapping from a logical project id to a local folder name |

`scope` is `global`, or `machine:<name>` for paths in the client's `machine_scoped` list. A
machine sees `global` plus its own scope.

### Row-level security

The server runs every data request in a transaction that does `SET LOCAL ROLE ccstore_app` and sets
`app.user_id`. `ccstore_app` is a non-login, non-owner role, so the policies apply even when the
server connects as a superuser. The policies are:
- read: the caller is a member of the row's store;
- write: the caller is a `writer` or `admin` of the row's store.

The HTTP layer checks the same rule first, to return 403 instead of a database error.

## Paths

- Logical paths are what the server stores. `projects/<folder>/...` becomes
  `projects/<project id>/...`.
- Project id: a folder under the home dir becomes `~` plus the rest of its encoded name (so
  `-home-me-x` becomes `~-x`), unless `ccstore project link` maps it explicitly. Any other folder
  keeps its encoded name (`-code-lightup`).
- Claude Code encodes a working dir by replacing every non-alphanumeric character with `-`.
- Text content has the home path replaced by `{{ccstore:home}}`. Any literal `{{ccstore:` already
  in the text is escaped first, so the rewrite is exactly reversible.

## File sync

State per store lives in `~/.config/ccstore/state-<store>.json`. For each path it holds the base,
meaning the server version and hash at the last sync. For each path, with L = local hash, S =
server hash and B = base:

| Condition | Action |
|---|---|
| L == S | record the base |
| only L changed | PUT with `If-Match: <server version>` (or DELETE) |
| only S changed | write the local file atomically (or delete it) |
| both changed | merge (below); a deleted side loses to a modified one |
| no base yet | a side that has no file counts as unchanged |

Merge: `.json` is a 3-way merge per key against the base version, `.jsonl` is a line union
(sorted by `timestamp` when every line has one), and anything else gets a conflict copy. A 409
from the server during a run is reported and resolved on the next run.

`push` performs only the uploads and merges, and `pull` only the downloads and merges. `sync`
does both.

## Transcripts

The client needs no state for transcripts. For each session it compares the local line count n
and the hash of line n-1 with the server's count k and hash of line k-1.
- n > k, prefixes match: upload lines k..n in chunks of 1000 lines or 8 MiB. The server checks
  `prev_sha` against line k-1.
- n < k, prefixes match: download k-n lines and append them. This is skipped while the local file
  ends mid-line (Claude is writing it).
- Prefixes differ: *diverged*. This is reported and nothing is written. It happens when the same
  session continued on two machines.
- A session only on the server is created locally under the mapped project folder.

## Hooks

`ccstore hooks install` adds these to `settings.json`:
- `SessionStart`: `ccstore pull --hook`
- `Stop` and `SessionEnd`: `ccstore push --hook --background`

`--hook` logs to `ccstore.log`, prints nothing (SessionStart output would enter Claude's
context), exits 0 on every error, uses a 10 s HTTP timeout, and skips the run if another sync
holds the lock. `--background` re-executes the binary detached (setsid on Unix,
DETACHED_PROCESS on Windows).

## Known limits (v1)

- Text files other than JSON and JSONL get a conflict copy rather than a line-level merge.
- Subagent transcripts (`projects/<p>/<session>/subagents/`) and tool-result files are not synced.
- Home rewriting assumes the home path does not appear as an unrelated substring (e.g.
  `/home/me` inside `/home/me2`).
- The server lists all file metadata on each run. This is fine for thousands of files. A delta
  cursor can come later.
