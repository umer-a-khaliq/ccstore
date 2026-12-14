// Package db is ccstore's Postgres layer: migrations, admin operations and the
// per-user data operations that run under row-level security.
package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/umer-a-khaliq/ccstore/internal/api"
)

//go:embed migrations/*.sql
var migrations embed.FS

// KeepVersions is how many versions of each file are kept for merging.
const KeepVersions = 20

var (
	ErrNotFound = errors.New("not found")
	ErrDiverged = errors.New("transcript history diverged")
)

// ConflictError is returned when an If-Match version does not match.
type ConflictError struct{ Current int64 }

func (e *ConflictError) Error() string {
	return fmt.Sprintf("version conflict: server has version %d", e.Current)
}

// DB wraps the connection pool.
type DB struct{ Pool *pgxpool.Pool }

// Open connects and pings the database.
func Open(ctx context.Context, url string) (*DB, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{Pool: pool}, nil
}

func (d *DB) Close() { d.Pool.Close() }

// Migrate applies embedded migrations that have not run yet.
func (d *DB) Migrate(ctx context.Context) error {
	conn, err := d.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(7270011)"); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock(7270011)") //nolint:errcheck
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		v, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		if err != nil {
			return fmt.Errorf("bad migration name %q", e.Name())
		}
		var done bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", v).Scan(&done); err != nil {
			return err
		}
		if done {
			continue
		}
		sql, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", e.Name(), err)
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", v)
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ---- admin operations (run as the connecting role, outside RLS) ----

// CreateUser adds a user with a personal store they administer.
func (d *DB) CreateUser(ctx context.Context, name string) (userID, storeID int64, err error) {
	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "INSERT INTO users (name) VALUES ($1) RETURNING id", name).Scan(&userID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "INSERT INTO stores (name, kind) VALUES ($1, 'personal') RETURNING id",
			"personal:"+name).Scan(&storeID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO members (store_id, user_id, role) VALUES ($1, $2, 'admin')", storeID, userID)
		return err
	})
	return
}

// CreateToken issues a new token for a user's machine and returns it in clear text.
// Only its hash is stored.
func (d *DB) CreateToken(ctx context.Context, user, machine string) (string, error) {
	var uid int64
	if err := d.Pool.QueryRow(ctx, "SELECT id FROM users WHERE name = $1", user).Scan(&uid); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("no user %q", user)
		}
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := "ccs_" + base64.RawURLEncoding.EncodeToString(raw)
	h := sha256.Sum256([]byte(tok))
	_, err := d.Pool.Exec(ctx, "INSERT INTO tokens (user_id, machine, hash) VALUES ($1, $2, $3)", uid, machine, h[:])
	return tok, err
}

// TokenInfo is a token listing row.
type TokenInfo struct {
	ID       int64
	User     string
	Machine  string
	Revoked  bool
	Created  time.Time
	LastUsed *time.Time
}

func (d *DB) ListTokens(ctx context.Context) ([]TokenInfo, error) {
	rows, err := d.Pool.Query(ctx, `SELECT t.id, u.name, t.machine, t.revoked, t.created_at, t.last_used
		FROM tokens t JOIN users u ON u.id = t.user_id ORDER BY t.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TokenInfo, error) {
		var t TokenInfo
		err := r.Scan(&t.ID, &t.User, &t.Machine, &t.Revoked, &t.Created, &t.LastUsed)
		return t, err
	})
}

func (d *DB) RevokeToken(ctx context.Context, id int64) error {
	ct, err := d.Pool.Exec(ctx, "UPDATE tokens SET revoked = true WHERE id = $1", id)
	if err == nil && ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// Principal is the authenticated caller of a request.
type Principal struct {
	TokenID int64
	UserID  int64
	User    string
	Machine string
}

// Authenticate resolves a bearer token.
func (d *DB) Authenticate(ctx context.Context, token string) (*Principal, error) {
	h := sha256.Sum256([]byte(token))
	var p Principal
	err := d.Pool.QueryRow(ctx, `SELECT t.id, u.id, u.name, t.machine FROM tokens t
		JOIN users u ON u.id = t.user_id WHERE t.hash = $1 AND NOT t.revoked`, h[:]).Scan(&p.TokenID, &p.UserID, &p.User, &p.Machine)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_, _ = d.Pool.Exec(ctx, "UPDATE tokens SET last_used = now() WHERE id = $1 AND (last_used IS NULL OR last_used < now() - interval '1 minute')", p.TokenID)
	return &p, nil
}

// Stores lists the stores a user belongs to.
func (d *DB) Stores(ctx context.Context, uid int64) ([]api.StoreInfo, error) {
	rows, err := d.Pool.Query(ctx, `SELECT s.id, s.name, s.kind, m.role FROM members m
		JOIN stores s ON s.id = m.store_id WHERE m.user_id = $1 ORDER BY s.kind, s.id`, uid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.StoreInfo, error) {
		var s api.StoreInfo
		err := r.Scan(&s.ID, &s.Name, &s.Kind, &s.Role)
		return s, err
	})
}

// Role returns the user's role in a store, or "" if not a member.
func (d *DB) Role(ctx context.Context, uid, store int64) (string, error) {
	var role string
	err := d.Pool.QueryRow(ctx, "SELECT role FROM members WHERE store_id = $1 AND user_id = $2", store, uid).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// ---- data operations (run as ccstore_app under RLS) ----

// AsUser runs fn in a transaction that is subject to row-level security for uid.
func (d *DB) AsUser(ctx context.Context, uid int64, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE ccstore_app"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT set_config('app.user_id', $1, true)", strconv.FormatInt(uid, 10)); err != nil {
			return err
		}
		return fn(tx)
	})
}

func SHA256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func ListFiles(ctx context.Context, tx pgx.Tx, store int64) ([]api.FileMeta, error) {
	rows, err := tx.Query(ctx, `SELECT path, scope, version, sha256, deleted, length(content), COALESCE(machine, ''), updated_at
		FROM files WHERE store_id = $1 ORDER BY path, scope`, store)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.FileMeta, error) {
		var f api.FileMeta
		err := r.Scan(&f.Path, &f.Scope, &f.Version, &f.SHA256, &f.Deleted, &f.Size, &f.Machine, &f.UpdatedAt)
		return f, err
	})
}

// GetFile returns a file's content; version 0 means the current version.
func GetFile(ctx context.Context, tx pgx.Tx, store int64, path, scope string, version int64) (api.FileMeta, []byte, error) {
	f := api.FileMeta{Path: path, Scope: scope}
	var content []byte
	var err error
	if version > 0 {
		err = tx.QueryRow(ctx, `SELECT version, sha256, deleted, content FROM file_versions
			WHERE store_id = $1 AND path = $2 AND scope = $3 AND version = $4`, store, path, scope, version).
			Scan(&f.Version, &f.SHA256, &f.Deleted, &content)
	} else {
		err = tx.QueryRow(ctx, `SELECT version, sha256, deleted, content FROM files
			WHERE store_id = $1 AND path = $2 AND scope = $3`, store, path, scope).
			Scan(&f.Version, &f.SHA256, &f.Deleted, &content)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return f, nil, ErrNotFound
	}
	f.Size = int64(len(content))
	return f, content, err
}

// PutFile writes (or, with deleted, tombstones) a file if its current version
// equals ifMatch (0 = the file must not exist yet).
func PutFile(ctx context.Context, tx pgx.Tx, store int64, path, scope string, ifMatch int64,
	content []byte, deleted bool, uid int64, machine string) (api.PutResult, error) {
	var cur int64
	err := tx.QueryRow(ctx, "SELECT version FROM files WHERE store_id = $1 AND path = $2 AND scope = $3 FOR UPDATE",
		store, path, scope).Scan(&cur)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return api.PutResult{}, err
	}
	if cur != ifMatch {
		return api.PutResult{}, &ConflictError{Current: cur}
	}
	if deleted {
		content = []byte{}
	}
	sha := ""
	if !deleted {
		sha = SHA256Hex(content)
	}
	next := cur + 1
	_, err = tx.Exec(ctx, `INSERT INTO files (store_id, path, scope, version, sha256, content, deleted, updated_by, machine, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (store_id, path, scope) DO UPDATE SET version = EXCLUDED.version, sha256 = EXCLUDED.sha256,
		content = EXCLUDED.content, deleted = EXCLUDED.deleted, updated_by = EXCLUDED.updated_by,
		machine = EXCLUDED.machine, updated_at = now()`,
		store, path, scope, next, sha, content, deleted, uid, machine)
	if err != nil {
		return api.PutResult{}, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO file_versions (store_id, path, scope, version, sha256, content, deleted, updated_by, machine)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, store, path, scope, next, sha, content, deleted, uid, machine)
	if err != nil {
		return api.PutResult{}, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM file_versions WHERE store_id = $1 AND path = $2 AND scope = $3 AND version <= $4`,
		store, path, scope, next-KeepVersions)
	return api.PutResult{Version: next, SHA256: sha}, err
}

func ListTranscripts(ctx context.Context, tx pgx.Tx, store int64) ([]api.TranscriptMeta, error) {
	rows, err := tx.Query(ctx, `SELECT session_id, project_id, line_count, last_sha FROM transcripts
		WHERE store_id = $1 ORDER BY session_id`, store)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.TranscriptMeta, error) {
		var t api.TranscriptMeta
		err := r.Scan(&t.SessionID, &t.ProjectID, &t.Count, &t.LastSHA)
		return t, err
	})
}

func lineSHA(ctx context.Context, tx pgx.Tx, store int64, session string, seq int) (string, error) {
	var sha string
	err := tx.QueryRow(ctx, "SELECT sha256 FROM transcript_lines WHERE store_id = $1 AND session_id = $2 AND seq = $3",
		store, session, seq).Scan(&sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrDiverged
	}
	return sha, err
}

// GetTranscript returns lines from seq `from` on, after checking that the
// caller's line from-1 matches ours.
func GetTranscript(ctx context.Context, tx pgx.Tx, store int64, session string, from int, prevSHA string, limit int) ([]string, error) {
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM transcripts WHERE store_id = $1 AND session_id = $2)",
		store, session).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	if from > 0 {
		sha, err := lineSHA(ctx, tx, store, session, from-1)
		if err != nil {
			return nil, err
		}
		if sha != prevSHA {
			return nil, ErrDiverged
		}
	}
	rows, err := tx.Query(ctx, `SELECT line FROM transcript_lines WHERE store_id = $1 AND session_id = $2 AND seq >= $3
		ORDER BY seq LIMIT $4`, store, session, from, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// AppendTranscript stores lines at seq from..from+len-1. Lines already held
// must match; anything else is a divergence and nothing is written.
func AppendTranscript(ctx context.Context, tx pgx.Tx, store int64, session string, req api.TranscriptAppend) (api.TranscriptMeta, error) {
	var count int
	err := tx.QueryRow(ctx, "SELECT line_count FROM transcripts WHERE store_id = $1 AND session_id = $2 FOR UPDATE",
		store, session).Scan(&count)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, "INSERT INTO transcripts (store_id, session_id, project_id) VALUES ($1, $2, $3)",
			store, session, req.ProjectID)
		count = 0
	}
	if err != nil {
		return api.TranscriptMeta{}, err
	}
	if req.From > count {
		return api.TranscriptMeta{}, ErrDiverged
	}
	if req.From > 0 {
		sha, err := lineSHA(ctx, tx, store, session, req.From-1)
		if err != nil {
			return api.TranscriptMeta{}, err
		}
		if sha != req.PrevSHA {
			return api.TranscriptMeta{}, ErrDiverged
		}
	}
	batch := &pgx.Batch{}
	for i, line := range req.Lines {
		seq := req.From + i
		sha := SHA256Hex([]byte(line))
		if seq < count {
			have, err := lineSHA(ctx, tx, store, session, seq)
			if err != nil {
				return api.TranscriptMeta{}, err
			}
			if have != sha {
				return api.TranscriptMeta{}, ErrDiverged
			}
			continue
		}
		batch.Queue("INSERT INTO transcript_lines (store_id, session_id, seq, sha256, line) VALUES ($1, $2, $3, $4, $5)",
			store, session, seq, sha, line)
	}
	if batch.Len() > 0 {
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return api.TranscriptMeta{}, err
		}
	}
	newCount := max(count, req.From+len(req.Lines))
	last := ""
	if newCount > 0 {
		if last, err = lineSHA(ctx, tx, store, session, newCount-1); err != nil {
			return api.TranscriptMeta{}, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE transcripts SET line_count = $3, last_sha = $4, project_id = $5, updated_at = now()
		WHERE store_id = $1 AND session_id = $2`, store, session, newCount, last, req.ProjectID)
	return api.TranscriptMeta{SessionID: session, ProjectID: req.ProjectID, Count: newCount, LastSHA: last}, err
}

func ListProjects(ctx context.Context, tx pgx.Tx, store int64) ([]api.Project, error) {
	rows, err := tx.Query(ctx, "SELECT project_id, machine, local_dir FROM projects WHERE store_id = $1 ORDER BY project_id, machine", store)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Project, error) {
		var p api.Project
		err := r.Scan(&p.ProjectID, &p.Machine, &p.LocalDir)
		return p, err
	})
}

// PutProject sets a mapping; an empty LocalDir removes it.
func PutProject(ctx context.Context, tx pgx.Tx, store int64, p api.Project) error {
	if p.LocalDir == "" {
		_, err := tx.Exec(ctx, "DELETE FROM projects WHERE store_id = $1 AND project_id = $2 AND machine = $3", store, p.ProjectID, p.Machine)
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO projects (store_id, project_id, machine, local_dir) VALUES ($1, $2, $3, $4)
		ON CONFLICT (store_id, project_id, machine) DO UPDATE SET local_dir = EXCLUDED.local_dir`,
		store, p.ProjectID, p.Machine, p.LocalDir)
	return err
}

// LeaseHeldError is returned when another session holds a live lease.
type LeaseHeldError struct{ Holder api.Lease }

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("held by session %s on %s (%s) until %s", e.Holder.Session, e.Holder.Machine, e.Holder.User,
		e.Holder.ExpiresAt.Format(time.RFC3339))
}

// AcquireLease takes or renews a lease. It succeeds when the key is free,
// expired, or already held by the same caller: the same token (server-side
// identity: one user on one machine) and the same session. Otherwise
// LeaseHeldError.
func AcquireLease(ctx context.Context, tx pgx.Tx, store int64, req api.LeaseRequest, p Principal) (api.Lease, error) {
	l := api.Lease{Kind: req.Kind, Key: req.Key, Session: req.Session, User: p.User, Machine: p.Machine}
	err := tx.QueryRow(ctx, `INSERT INTO leases AS l (store_id, kind, key, holder_session, holder_token, holder_user, machine, acquired_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now() + make_interval(secs => $8))
		ON CONFLICT (store_id, kind, key) DO UPDATE SET
			acquired_at = CASE WHEN l.holder_session = EXCLUDED.holder_session AND l.holder_token = EXCLUDED.holder_token
			                        AND l.expires_at > now()
			                   THEN l.acquired_at ELSE now() END,
			holder_session = EXCLUDED.holder_session, holder_token = EXCLUDED.holder_token,
			holder_user = EXCLUDED.holder_user, machine = EXCLUDED.machine, expires_at = EXCLUDED.expires_at
		WHERE (l.holder_session = EXCLUDED.holder_session AND l.holder_token = EXCLUDED.holder_token)
		   OR l.expires_at <= now()
		RETURNING acquired_at, expires_at`,
		store, req.Kind, req.Key, req.Session, p.TokenID, p.UserID, p.Machine, float64(req.TTLSeconds)).Scan(&l.AcquiredAt, &l.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		held := api.Lease{Kind: req.Kind, Key: req.Key}
		err = tx.QueryRow(ctx, `SELECT l.holder_session, COALESCE(u.name, ''), l.machine, l.acquired_at, l.expires_at
			FROM leases l LEFT JOIN users u ON u.id = l.holder_user
			WHERE l.store_id = $1 AND l.kind = $2 AND l.key = $3`, store, req.Kind, req.Key).
			Scan(&held.Session, &held.User, &held.Machine, &held.AcquiredAt, &held.ExpiresAt)
		if err != nil {
			return l, err
		}
		return l, &LeaseHeldError{Holder: held}
	}
	return l, err
}

// ListLeases returns the live leases of a store.
func ListLeases(ctx context.Context, tx pgx.Tx, store int64) ([]api.Lease, error) {
	rows, err := tx.Query(ctx, `SELECT l.kind, l.key, l.holder_session, COALESCE(u.name, ''), l.machine, l.acquired_at, l.expires_at
		FROM leases l LEFT JOIN users u ON u.id = l.holder_user
		WHERE l.store_id = $1 AND l.expires_at > now() ORDER BY l.kind, l.key`, store)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (api.Lease, error) {
		var l api.Lease
		err := r.Scan(&l.Kind, &l.Key, &l.Session, &l.User, &l.Machine, &l.AcquiredAt, &l.ExpiresAt)
		return l, err
	})
}

// ReleaseLeases drops the caller's leases for a session (all of them, or the
// one kind/key given); only leases taken with the caller's token match. With
// force, it drops kind/key whoever holds it.
func ReleaseLeases(ctx context.Context, tx pgx.Tx, store int64, token int64, session, kind, key string, force bool) (int64, error) {
	var sql string
	var args []any
	switch {
	case force:
		sql, args = "DELETE FROM leases WHERE store_id = $1 AND kind = $2 AND key = $3", []any{store, kind, key}
	case kind != "":
		sql, args = "DELETE FROM leases WHERE store_id = $1 AND holder_token = $2 AND holder_session = $3 AND kind = $4 AND key = $5",
			[]any{store, token, session, kind, key}
	default:
		sql, args = "DELETE FROM leases WHERE store_id = $1 AND holder_token = $2 AND holder_session = $3",
			[]any{store, token, session}
	}
	ct, err := tx.Exec(ctx, sql, args...)
	return ct.RowsAffected(), err
}
