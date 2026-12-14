package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/umer-a-khaliq/ccstore/internal/client"
)

func (m *machine) hook(t *testing.T, event string, in client.HookInput) client.HookResult {
	t.Helper()
	t.Setenv("HOME", m.home)
	t.Setenv("CCSTORE_CONFIG_DIR", m.cfgDir)
	in.HookEventName = event
	return client.RunHook(context.Background(), m.cfg, event, in, testLog{t, m.name + " hook"})
}

func editInput(session, path string) client.HookInput {
	in := client.HookInput{SessionID: session, ToolName: "Edit"}
	in.ToolInput.FilePath = path
	return in
}

func TestSessionLeases(t *testing.T) {
	d, srv := setup(t)
	_, store, _ := d.CreateUser(context.Background(), "umer")
	a := newMachine(t, d, srv, "umer", "dune", "home")
	b := newMachine(t, d, srv, "umer", "tc1", "home")
	const s1, s2 = "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"

	if r := a.hook(t, "prompt", client.HookInput{SessionID: s1}); r.Block {
		t.Fatalf("A blocked on its own session: %s", r.Message)
	}
	if r := a.hook(t, "prompt", client.HookInput{SessionID: s1}); r.Block {
		t.Fatal("renewal blocked")
	}
	r := b.hook(t, "prompt", client.HookInput{SessionID: s1})
	if !r.Block || !strings.Contains(r.Message, "active on umer on dune") || !strings.Contains(r.Message, "--fork-session") {
		t.Fatalf("B not blocked from A's session: %+v", r)
	}
	if r := b.hook(t, "prompt", client.HookInput{SessionID: s2}); r.Block {
		t.Fatal("B blocked on a different session")
	}
	// Session end detaches a push that releases the session's leases.
	if r := a.hook(t, "session-end", client.HookInput{SessionID: s1}); strings.Join(r.Background, " ") != "push --hook --release-session "+s1 {
		t.Fatalf("session-end background = %v", r.Background)
	}
	if err := client.NewHTTP(a.cfg, 5*time.Second).ReleaseLeases(context.Background(), store, client.LeaseHolder("dune", s1), "", "", false); err != nil {
		t.Fatal(err)
	}
	if r := b.hook(t, "prompt", client.HookInput{SessionID: s1}); r.Block {
		t.Fatalf("B still blocked after release: %s", r.Message)
	}

	// B is behind: A added lines that B's loaded copy lacks.
	const s3 = "aaaaaaaa-0000-4000-8000-000000000003"
	a.write(t, "projects/-code/"+s3+".jsonl", "{\"n\":1}\n{\"n\":2}\n{\"n\":3}\n")
	a.sync(t, client.ModePush)
	b.write(t, "projects/-code/"+s3+".jsonl", "{\"n\":1}\n")
	in := client.HookInput{SessionID: s3, TranscriptPath: b.claude("projects/-code/" + s3 + ".jsonl")}
	if r := b.hook(t, "prompt", in); !r.Block || !strings.Contains(r.Message, "2 newer entries") {
		t.Fatalf("B not told it is behind: %+v", r)
	}
	b.sync(t, client.ModePull)
	if r := b.hook(t, "prompt", in); r.Block {
		t.Fatalf("B blocked after pulling: %s", r.Message)
	}
	// Ahead of the server (lines not pushed yet): allowed.
	f, _ := os.OpenFile(b.claude("projects/-code/"+s3+".jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{\"n\":4}\n")
	f.Close()
	if r := b.hook(t, "prompt", in); r.Block {
		t.Fatalf("blocked while ahead: %s", r.Message)
	}
}

func TestFileLeases(t *testing.T) {
	d, srv := setup(t)
	d.CreateUser(context.Background(), "umer")
	a := newMachine(t, d, srv, "umer", "dune", "home")
	b := newMachine(t, d, srv, "umer", "tc1", "home")
	const sa, sb = "bbbbbbbb-0000-4000-8000-00000000000a", "bbbbbbbb-0000-4000-8000-00000000000b"
	const mem = "projects/-code/memory/MEMORY.md"
	a.write(t, mem, "v1\n")
	a.sync(t, client.ModeSync)
	b.sync(t, client.ModeSync)

	if r := a.hook(t, "pre-edit", editInput(sa, a.claude(mem))); r.Block {
		t.Fatalf("A blocked: %s", r.Message)
	}
	r := b.hook(t, "pre-edit", editInput(sb, b.claude(mem)))
	if !r.Block || !strings.Contains(r.Message, "being edited by umer on dune") {
		t.Fatalf("B not blocked while A edits: %+v", r)
	}
	a.write(t, mem, "v2 from A\n")
	a.hook(t, "post-edit", editInput(sa, a.claude(mem)))

	// Read before write: B's copy is stale, so it is refreshed and the edit refused once.
	r = b.hook(t, "pre-edit", editInput(sb, b.claude(mem)))
	if !r.Block || !strings.Contains(r.Message, "updated from the server") {
		t.Fatalf("B not refreshed: %+v", r)
	}
	if got := b.read(t, mem); got != "v2 from A\n" {
		t.Fatalf("B copy = %q", got)
	}
	if r := b.hook(t, "pre-edit", editInput(sb, b.claude(mem))); r.Block {
		t.Fatalf("B blocked after refresh: %s", r.Message)
	}
	b.write(t, mem, "v3 from B\n")
	b.hook(t, "post-edit", editInput(sb, b.claude(mem)))
	a.sync(t, client.ModePull)
	if got := a.read(t, mem); got != "v3 from B\n" {
		t.Fatalf("A copy = %q", got)
	}

	// Two sessions on the same machine lock each other out too.
	const sa2 = "bbbbbbbb-0000-4000-8000-0000000000a2"
	a.hook(t, "pre-edit", editInput(sa, a.claude(mem)))
	if r := a.hook(t, "pre-edit", editInput(sa2, a.claude(mem))); !r.Block {
		t.Fatal("second session on the same machine not blocked")
	}
	a.hook(t, "post-edit", editInput(sa, a.claude(mem)))

	// Files ccstore does not sync are never locked.
	if r := b.hook(t, "pre-edit", editInput(sb, "/code/project/main.go")); r.Block {
		t.Fatal("project file blocked")
	}
	if r := b.hook(t, "pre-edit", editInput(sb, b.claude(".credentials.json"))); r.Block {
		t.Fatal("excluded file blocked")
	}
}

func TestHooksFailOpen(t *testing.T) {
	d, srv := setup(t)
	d.CreateUser(context.Background(), "umer")
	a := newMachine(t, d, srv, "umer", "dune", "home")
	a.cfg.Server = "http://127.0.0.1:1" // nothing listens there
	const s = "cccccccc-0000-4000-8000-000000000001"
	for _, ev := range []string{"session-start", "prompt", "pre-edit", "post-edit", "stop"} {
		start := time.Now()
		if r := a.hook(t, ev, editInput(s, a.claude("CLAUDE.md"))); r.Block {
			t.Fatalf("%s blocked with the server down: %s", ev, r.Message)
		}
		if time.Since(start) > 7*time.Second {
			t.Fatalf("%s took %s with the server down", ev, time.Since(start))
		}
	}
	if _, err := os.Stat(a.cfgDir + "/offline"); err != nil {
		t.Fatal("offline marker not written after a network failure")
	}
	// Back online: the marker is still fresh, so the hook skips the server;
	// once it is cleared, normal checking resumes.
	a.cfg.Server = srv.URL
	os.Remove(a.cfgDir + "/offline")
	if r := a.hook(t, "prompt", client.HookInput{SessionID: s}); r.Block {
		t.Fatalf("blocked online: %s", r.Message)
	}
}
