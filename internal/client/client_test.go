package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		pat, p string
		want   bool
	}{
		{"CLAUDE*.md", "CLAUDE.md", true},
		{"CLAUDE*.md", "CLAUDE-common.md", true},
		{"CLAUDE*.md", "x/CLAUDE.md", false},
		{"skills/**", "skills/a/SKILL.md", true},
		{"skills/**", "skills", true},
		{"projects/*/memory/**", "projects/-code/memory/MEMORY.md", true},
		{"projects/*/memory/**", "projects/-code/abc.jsonl", false},
		{"**/.env", "a/b/.env", true},
		{"**/.env", ".env", true},
		{"**/*.pem", "skills/x/key.pem", true},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.p); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.pat, c.p, got, c.want)
		}
	}
}

func TestAllowed(t *testing.T) {
	c := &Config{}
	for p, want := range map[string]bool{
		"settings.json":                   true,
		"settings.local.json":             false,
		".credentials.json":               false,
		"projects/-code/memory/MEMORY.md": true,
		"projects/-code/abc.jsonl":        false, // transcripts sync separately
		"skills/synced/x/SKILL.md":        false,
		"skills/mine/SKILL.md":            true,
		"history.jsonl":                   true,
		"skills/mine/.env":                false,
	} {
		if got := c.Allowed(p); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestEncodeDir(t *testing.T) {
	if got := EncodeDir("/code/lightup"); got != "-code-lightup" {
		t.Fatal(got)
	}
	if got := EncodeDir(`C:\Users\me\x.y`); got != "C--Users-me-x-y" {
		t.Fatal(got)
	}
}

func TestPathMap(t *testing.T) {
	m := NewPathMap("/home/umer", map[string]string{"lightup": "C--code-lightup"})
	for local, logical := range map[string]string{
		"-home-umer":      "~",
		"-home-umer-foo":  "~-foo",
		"-home-umerx":     "-home-umerx",
		"-code":           "-code",
		"C--code-lightup": "lightup",
		"projects":        "projects",
	} {
		if got := m.ProjectID(local); got != logical {
			t.Errorf("ProjectID(%q) = %q, want %q", local, got, logical)
		}
		if local == "projects" {
			continue
		}
		if back := m.LocalDir(logical); back != local {
			t.Errorf("LocalDir(%q) = %q, want %q", logical, back, local)
		}
	}
	other := NewPathMap("/Users/umer", nil)
	if got := other.ToLocal(m.ToLogical("projects/-home-umer-foo/memory/a.md")); got != "projects/-Users-umer-foo/memory/a.md" {
		t.Errorf("cross-machine path = %q", got)
	}
}

func TestSafeRel(t *testing.T) {
	for p, want := range map[string]bool{
		"a/b":         true,
		"../x":        false,
		"a/../../x":   false,
		"/etc/passwd": false,
		`a\b`:         false,
		"C:x":         false,
		"":            false,
	} {
		if SafeRel(p) != want {
			t.Errorf("SafeRel(%q) != %v", p, want)
		}
	}
}

func TestRewriter(t *testing.T) {
	r := Rewriter{Home: "/home/umer"}
	in := []byte(`{"cwd":"/home/umer/code"}`)
	out := r.Out(in)
	if string(out) != `{"cwd":"{{ccstore:home}}/code"}` {
		t.Fatal(string(out))
	}
	if string(Rewriter{Home: "/Users/u"}.In(out)) != `{"cwd":"/Users/u/code"}` {
		t.Fatal("In")
	}
	// Literal tokens and look-alikes round-trip unchanged on any machine.
	for _, s := range []string{"echo ${HOME}/x", "{{ccstore:home}} {{ccstore:esc}} {{ccstore:", "/home/umer/{{ccstore:home}}"} {
		stored := r.Out([]byte(s))
		if got := string(r.In(stored)); got != s {
			t.Errorf("round trip %q -> %q -> %q", s, stored, got)
		}
		if strings.Contains(s, "/home/umer") {
			continue
		}
		if got := string(Rewriter{Home: "/Users/u"}.In(stored)); got != s {
			t.Errorf("cross-machine %q -> %q", s, got)
		}
	}
	bin := []byte{0xff, 0xfe, '/', 'h'}
	if string(r.Out(bin)) != string(bin) {
		t.Fatal("binary changed")
	}
}

func TestMergeJSONL(t *testing.T) {
	s := []byte(`{"display":"a","timestamp":1}` + "\n" + `{"display":"c","timestamp":3}` + "\n")
	l := []byte(`{"display":"a","timestamp":1}` + "\n" + `{"display":"b","timestamp":2}` + "\n")
	got, ok := Merge("history.jsonl", nil, s, l)
	if !ok {
		t.Fatal("not merged")
	}
	want := `{"display":"a","timestamp":1}` + "\n" + `{"display":"b","timestamp":2}` + "\n" + `{"display":"c","timestamp":3}` + "\n"
	if string(got) != want {
		t.Fatalf("got\n%s", got)
	}
}

func TestMergeJSON(t *testing.T) {
	base := `{"model":"a","env":{"X":"1"},"theme":"dark"}`
	server := `{"model":"b","env":{"X":"1","Y":"2"},"theme":"dark"}`
	local := `{"model":"a","env":{"X":"1","Z":"3"},"theme":"light"}`
	got, ok := Merge("settings.json", []byte(base), []byte(server), []byte(local))
	if !ok {
		t.Fatal("not merged")
	}
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatal(err)
	}
	env := m["env"].(map[string]any)
	if m["model"] != "b" || m["theme"] != "light" || env["Y"] != "2" || env["Z"] != "3" || env["X"] != "1" {
		t.Fatalf("bad merge: %s", got)
	}
	if _, ok := Merge("notes.md", nil, []byte("a"), []byte("b")); ok {
		t.Fatal("markdown should not auto-merge")
	}
}

func TestInstallHooks(t *testing.T) {
	dir := t.TempDir()
	orig := `{"model":"x","hooks":{"Stop":[{"hooks":[{"type":"command","command":"notify-send done"}]}]}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // idempotent
		if _, err := InstallHooks(dir, false); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	s := string(b)
	if strings.Count(s, "ccstore hook ") != 6 || strings.Count(s, `"matcher": "Edit|Write|MultiEdit|NotebookEdit"`) != 2 ||
		!strings.Contains(s, "notify-send done") || !strings.Contains(s, `"model": "x"`) {
		t.Fatalf("install:\n%s", s)
	}
	if _, err := InstallHooks(dir, true); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "settings.json"))
	if strings.Contains(string(b), "ccstore") || !strings.Contains(string(b), "notify-send done") {
		t.Fatalf("uninstall:\n%s", b)
	}
}
