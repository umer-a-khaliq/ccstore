// Package e2e runs the server against a real Postgres and syncs two simulated
// machines through it. Set CCSTORE_TEST_DATABASE_URL to an empty, throwaway
// database to run it (e.g. `make test-db`); it is skipped otherwise.
package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/umer-a-khaliq/ccstore/internal/client"
	"github.com/umer-a-khaliq/ccstore/internal/db"
	"github.com/umer-a-khaliq/ccstore/internal/server"
)

type machine struct {
	name, home, cfgDir string
	cfg                *client.Config
}

func (m *machine) claude(p string) string {
	return filepath.Join(m.home, ".claude", filepath.FromSlash(p))
}

func (m *machine) write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.claude(p)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.claude(p), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (m *machine) read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(m.claude(p))
	if err != nil {
		t.Fatalf("%s: %v", m.name, err)
	}
	return string(b)
}

func (m *machine) sync(t *testing.T, mode client.Mode) *client.Report {
	t.Helper()
	t.Setenv("HOME", m.home)
	t.Setenv("CCSTORE_CONFIG_DIR", m.cfgDir)
	rep, err := client.Run(context.Background(), m.cfg, client.Options{Mode: mode, Timeout: 10 * time.Second, Log: testLog{t, m.name}})
	if err != nil {
		t.Fatalf("%s sync: %v", m.name, err)
	}
	t.Logf("%s: %s", m.name, rep)
	return rep
}

type testLog struct {
	t    *testing.T
	name string
}

func (l testLog) Write(p []byte) (int, error) {
	l.t.Logf("%s: %s", l.name, strings.TrimSpace(string(p)))
	return len(p), nil
}

func setup(t *testing.T) (*db.DB, *httptest.Server) {
	url := os.Getenv("CCSTORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("CCSTORE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	d, err := db.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	// Start from an empty schema.
	_, err = d.Pool.Exec(ctx, `DROP TABLE IF EXISTS leases, projects, transcript_lines, transcripts, file_versions, files,
		members, stores, tokens, users, schema_migrations CASCADE;
		DROP FUNCTION IF EXISTS ccstore_can_write(bigint), ccstore_can_read(bigint), ccstore_uid()`)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Migrate(ctx); err != nil { // idempotent
		t.Fatal(err)
	}
	srv := httptest.NewServer((&server.Server{DB: d, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler())
	t.Cleanup(func() { srv.Close(); d.Close() })
	return d, srv
}

func newMachine(t *testing.T, d *db.DB, srv *httptest.Server, user, name, homeName string) *machine {
	tok, err := d.CreateToken(context.Background(), user, name)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	m := &machine{name: name, home: filepath.Join(root, homeName), cfgDir: filepath.Join(root, "cfg")}
	m.cfg = &client.Config{Server: srv.URL, Token: tok, Machine: name, ClaudeDir: filepath.Join(m.home, ".claude")}
	if err := os.MkdirAll(m.cfg.ClaudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTwoMachines(t *testing.T) {
	d, srv := setup(t)
	if _, _, err := d.CreateUser(context.Background(), "umer"); err != nil {
		t.Fatal(err)
	}
	a := newMachine(t, d, srv, "umer", "dune", "home-a")
	b := newMachine(t, d, srv, "umer", "tc1", "home-b")

	// Machine A has memory, settings, a transcript and secrets.
	a.write(t, "CLAUDE.md", "global rules\n")
	a.write(t, "settings.json", `{"model":"opus","env":{"A":"1"}}`+"\n")
	a.write(t, "projects/-code/memory/MEMORY.md", "- fact one, see "+a.home+"/notes\n")
	a.write(t, "projects/-code/s1.jsonl", `{"n":1,"cwd":"`+a.home+`/x"}`+"\n"+`{"n":2}`+"\n")
	a.write(t, ".credentials.json", `{"secret":"x"}`)
	a.write(t, "settings.local.json", `{"local":true}`)
	a.sync(t, client.ModePush)

	rows, _ := d.Pool.Query(context.Background(), "SELECT path FROM files")
	paths, _ := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, p := range paths {
		if strings.Contains(p, "credentials") || strings.Contains(p, "settings.local") {
			t.Fatalf("secret file reached the database: %s", p)
		}
	}

	// Machine B pulls everything, with its own home path substituted.
	b.sync(t, client.ModePull)
	if got := b.read(t, "CLAUDE.md"); got != "global rules\n" {
		t.Fatalf("CLAUDE.md = %q", got)
	}
	if got := b.read(t, "projects/-code/memory/MEMORY.md"); got != "- fact one, see "+b.home+"/notes\n" {
		t.Fatalf("memory = %q", got)
	}
	if got := b.read(t, "projects/-code/s1.jsonl"); got != `{"n":1,"cwd":"`+b.home+`/x"}`+"\n"+`{"n":2}`+"\n" {
		t.Fatalf("transcript = %q", got)
	}
	if _, err := os.Stat(b.claude(".credentials.json")); err == nil {
		t.Fatal("credentials pulled")
	}

	// Transcript grows on B, comes back to A by append.
	f, _ := os.OpenFile(b.claude("projects/-code/s1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"n":3}` + "\n")
	f.Close()
	b.sync(t, client.ModePush)
	a.sync(t, client.ModePull)
	if !strings.HasSuffix(a.read(t, "projects/-code/s1.jsonl"), `{"n":2}`+"\n"+`{"n":3}`+"\n") {
		t.Fatalf("A transcript = %q", a.read(t, "projects/-code/s1.jsonl"))
	}

	// settings.json changed on both sides merges key by key.
	a.write(t, "settings.json", `{"model":"opus","env":{"A":"1","FROM_A":"1"}}`+"\n")
	b.write(t, "settings.json", `{"model":"sonnet","env":{"A":"1"}}`+"\n")
	a.sync(t, client.ModeSync)
	if rep := b.sync(t, client.ModeSync); rep.Merged != 1 {
		t.Fatalf("expected a merge, got %s", rep)
	}
	a.sync(t, client.ModeSync)
	for _, m := range []*machine{a, b} {
		s := m.read(t, "settings.json")
		if !strings.Contains(s, `"sonnet"`) || !strings.Contains(s, `"FROM_A"`) {
			t.Fatalf("%s settings = %s", m.name, s)
		}
	}

	// A memory file changed on both sides keeps both copies.
	a.write(t, "projects/-code/memory/MEMORY.md", "A version\n")
	b.write(t, "projects/-code/memory/MEMORY.md", "B version\n")
	a.sync(t, client.ModeSync)
	if rep := b.sync(t, client.ModeSync); rep.Conflicts != 1 {
		t.Fatalf("expected a conflict, got %s", rep)
	}
	if got := b.read(t, "projects/-code/memory/MEMORY.md"); got != "A version\n" {
		t.Fatalf("B memory = %q", got)
	}
	matches, _ := filepath.Glob(b.claude("projects/-code/memory/MEMORY.conflict-tc1-*.md"))
	if len(matches) != 1 {
		t.Fatalf("conflict copy missing: %v", matches)
	}
	b.sync(t, client.ModeSync) // conflict copy goes up
	a.sync(t, client.ModeSync)
	if m, _ := filepath.Glob(a.claude("projects/-code/memory/MEMORY.conflict-tc1-*.md")); len(m) != 1 {
		t.Fatal("conflict copy did not reach A")
	}

	// Deletes propagate.
	os.Remove(a.claude("CLAUDE.md"))
	a.sync(t, client.ModeSync)
	b.sync(t, client.ModeSync)
	if _, err := os.Stat(b.claude("CLAUDE.md")); err == nil {
		t.Fatal("delete did not propagate")
	}

	// A second run changes nothing.
	if rep := a.sync(t, client.ModeSync); rep.Pushed+rep.Pulled+rep.Merged+rep.Conflicts+rep.Errors+rep.TranscriptLinesUp != 0 {
		t.Fatalf("not idempotent: %s", rep)
	}
}

func TestFreshMachine(t *testing.T) {
	d, srv := setup(t)
	d.CreateUser(context.Background(), "umer")
	a := newMachine(t, d, srv, "umer", "dune", "home")
	b := newMachine(t, d, srv, "umer", "tc1", "home")
	a.write(t, "CLAUDE.md", "rules\n")
	a.write(t, "projects/-code/s.jsonl", "{\"n\":1}\n")
	a.sync(t, client.ModeSync)
	if err := os.RemoveAll(b.cfg.ClaudeDir); err != nil { // no ~/.claude at all yet
		t.Fatal(err)
	}
	if rep := b.sync(t, client.ModePull); rep.Pulled != 1 || rep.TranscriptLinesDown != 1 {
		t.Fatalf("fresh pull: %s", rep)
	}
	if got := b.read(t, "CLAUDE.md"); got != "rules\n" {
		t.Fatalf("CLAUDE.md = %q", got)
	}
}

func TestDivergedTranscript(t *testing.T) {
	d, srv := setup(t)
	d.CreateUser(context.Background(), "umer")
	a := newMachine(t, d, srv, "umer", "dune", "home")
	b := newMachine(t, d, srv, "umer", "tc1", "home")
	const sid = "0c9d3a52-1111-4222-8333-444455556666"
	line := func(kv string) string { return `{"sessionId":"` + sid + `",` + kv + "}\n" }
	a.write(t, "projects/-code/"+sid+".jsonl", line(`"n":1`)+line(`"a":2`))
	b.write(t, "projects/-code/"+sid+".jsonl", line(`"n":1`)+line(`"b":2`))
	a.sync(t, client.ModeSync)
	if rep := b.sync(t, client.ModeSync); rep.Diverged != 1 || rep.TranscriptLinesUp != 2 {
		t.Fatalf("expected divergence + fork upload, got %s", rep)
	}
	if got := b.read(t, "projects/-code/"+sid+".jsonl"); got != line(`"n":1`)+line(`"b":2`) {
		t.Fatalf("diverged transcript was modified: %q", got)
	}
	// The fork reaches A as a separate conversation with its own session id.
	a.sync(t, client.ModeSync)
	files, _ := filepath.Glob(a.claude("projects/-code/*.jsonl"))
	if len(files) != 2 {
		t.Fatalf("A transcripts: %v", files)
	}
	for _, f := range files {
		if strings.Contains(f, sid) {
			continue
		}
		b, _ := os.ReadFile(f)
		fid := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if !strings.Contains(string(b), `"sessionId":"`+fid+`"`) || !strings.Contains(string(b), `"b":2`) || strings.Contains(string(b), sid) {
			t.Fatalf("fork content: %s", b)
		}
	}
	// Repeated runs neither re-upload the fork nor pull it back onto B.
	if rep := b.sync(t, client.ModeSync); rep.TranscriptLinesUp != 0 || rep.TranscriptLinesDown != 0 {
		t.Fatalf("fork not idempotent: %s", rep)
	}
	if m, _ := filepath.Glob(b.claude("projects/-code/*.jsonl")); len(m) != 1 {
		t.Fatalf("B pulled its own fork: %v", m)
	}
}

func TestIsolation(t *testing.T) {
	d, srv := setup(t)
	ctx := context.Background()
	_, aliceStore, _ := d.CreateUser(ctx, "alice")
	d.CreateUser(ctx, "bob")
	bobTok, _ := d.CreateToken(ctx, "bob", "pc")

	req, _ := http.NewRequest("GET", srv.URL+"/v1/stores/"+itoa(aliceStore)+"/files", nil)
	req.Header.Set("Authorization", "Bearer "+bobTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob reading alice's store: HTTP %d", resp.StatusCode)
	}

	// Row-level security holds even if the HTTP role check were bypassed.
	var bobID int64
	d.Pool.QueryRow(ctx, "SELECT id FROM users WHERE name = 'bob'").Scan(&bobID)
	err = d.AsUser(ctx, bobID, func(tx pgx.Tx) error {
		_, err := db.PutFile(ctx, tx, aliceStore, "x.md", "global", 0, []byte("x"), false, bobID, "pc")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("RLS did not block a write to another store: %v", err)
	}

	req, _ = http.NewRequest("GET", srv.URL+"/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer nope")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: HTTP %d", resp.StatusCode)
	}
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }
