package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/umer-a-khaliq/ccstore/internal/api"
)

// MaxFileSize skips larger files (logged, not synced).
const MaxFileSize = 32 << 20

// Transcript upload chunk limits.
const (
	chunkLines = 1000
	chunkBytes = 8 << 20
)

type Mode int

const (
	ModeSync Mode = iota // push and pull
	ModePush             // local changes up (merges included)
	ModePull             // server changes down (merges included)
)

func (m Mode) push() bool { return m != ModePull }
func (m Mode) pull() bool { return m != ModePush }

// Options control one run.
type Options struct {
	Mode    Mode
	DryRun  bool
	Timeout time.Duration // HTTP timeout per request
	Log     io.Writer     // one line per action
	// Only restricts the run to these local paths (relative to the Claude
	// dir, slash-separated) and skips transcripts. Used by the edit hooks.
	Only []string
}

// Report counts what a run did.
type Report struct {
	Pushed, Pulled, Deleted, Merged, Conflicts, Diverged, Skipped, Errors int
	TranscriptLinesUp, TranscriptLinesDown                                int
}

func (r *Report) String() string {
	return fmt.Sprintf("files: %d pushed, %d pulled, %d deleted, %d merged, %d conflicts; transcripts: %d lines up, %d down, %d diverged; %d skipped, %d errors",
		r.Pushed, r.Pulled, r.Deleted, r.Merged, r.Conflicts, r.TranscriptLinesUp, r.TranscriptLinesDown, r.Diverged, r.Skipped, r.Errors)
}

type engine struct {
	cfg   *Config
	opts  Options
	cl    *HTTP
	store int64
	pm    *PathMap
	rw    Rewriter
	dir   string
	state *State
	rep   Report
}

func (e *engine) logf(format string, a ...any) {
	if e.opts.Log != nil {
		prefix := ""
		if e.opts.DryRun {
			prefix = "[dry-run] "
		}
		fmt.Fprintf(e.opts.Log, prefix+format+"\n", a...)
	}
}

func (e *engine) fail(what string, err error) {
	e.rep.Errors++
	e.logf("error: %s: %v", what, err)
}

// ResolveStore returns the configured store, or the caller's personal store.
func ResolveStore(ctx context.Context, cfg *Config, cl *HTTP) (int64, api.WhoAmI, error) {
	who, err := cl.WhoAmI(ctx)
	if err != nil {
		return 0, who, err
	}
	if cfg.StoreID != 0 {
		return cfg.StoreID, who, nil
	}
	for _, s := range who.Stores {
		if s.Kind == "personal" {
			return s.ID, who, nil
		}
	}
	return 0, who, errors.New("no personal store for this user; set store_id in the config")
}

// Run syncs the Claude dir with the server.
func Run(ctx context.Context, cfg *Config, opts Options) (*Report, error) {
	cl := NewHTTP(cfg, opts.Timeout)
	store, _, err := ResolveStore(ctx, cfg, cl)
	if err != nil {
		return nil, err
	}
	return runStore(ctx, cfg, opts, cl, store)
}

func runStore(ctx context.Context, cfg *Config, opts Options, cl *HTTP, store int64) (*Report, error) {
	projects, err := cl.ListProjects(ctx, store)
	if err != nil {
		return nil, err
	}
	links := map[string]string{}
	for _, p := range projects {
		if p.Machine == cfg.Machine {
			links[p.ProjectID] = p.LocalDir
		}
	}
	home, _ := os.UserHomeDir()
	state, err := LoadState(store)
	if err != nil {
		return nil, err
	}
	e := &engine{cfg: cfg, opts: opts, cl: cl, store: store, pm: NewPathMap(home, links),
		rw: Rewriter{Home: home}, dir: cfg.Dir(), state: state}
	if err := e.syncFiles(ctx); err != nil {
		return &e.rep, err
	}
	if !opts.DryRun {
		if err := state.Save(); err != nil {
			return &e.rep, err
		}
	}
	if !cfg.NoTranscripts && opts.Only == nil {
		if err := e.syncTranscripts(ctx); err != nil {
			return &e.rep, err
		}
	}
	return &e.rep, nil
}

// ---- whole files ----

type localFile struct {
	rel     string // local path relative to the Claude dir, slash-separated
	content []byte // normalised (home rewritten)
	sha     string
}

type entry struct {
	path, scope string
	local       *localFile
	remote      *api.FileMeta
}

// walk calls fn for each regular file under the Claude dir (symlinks are skipped).
func (e *engine) walk(fn func(rel, abs string, size int64)) error {
	if _, err := os.Stat(e.dir); errors.Is(err, fs.ErrNotExist) {
		return nil // fresh machine: nothing local yet, pull creates the dir
	}
	return filepath.WalkDir(e.dir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil {
			if abs == e.dir {
				return err
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(e.dir, abs)
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		fn(filepath.ToSlash(rel), abs, info.Size())
		return nil
	})
}

func (e *engine) syncFiles(ctx context.Context) error {
	entries := map[string]*entry{}
	get := func(p, scope string) *entry {
		k := fileKey(scope, p)
		if entries[k] == nil {
			entries[k] = &entry{path: p, scope: scope}
		}
		return entries[k]
	}
	var only map[string]bool
	if e.opts.Only != nil {
		only = map[string]bool{}
		for _, p := range e.opts.Only {
			only[p] = true
		}
	}
	err := e.walk(func(rel, abs string, size int64) {
		if !e.cfg.Allowed(rel) || (only != nil && !only[rel]) {
			return
		}
		if size > MaxFileSize {
			e.rep.Skipped++
			e.logf("skip %s: %d bytes is over the %d limit", rel, size, MaxFileSize)
			return
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			e.fail("read "+rel, err)
			return
		}
		b = e.rw.Out(b)
		get(e.pm.ToLogical(rel), e.cfg.Scope(rel)).local = &localFile{rel: rel, content: b, sha: sha(b)}
	})
	if err != nil {
		return err
	}
	remote, err := e.cl.ListFiles(ctx, e.store)
	if err != nil {
		return err
	}
	for i := range remote {
		r := &remote[i]
		if r.Scope != "global" && r.Scope != "machine:"+e.cfg.Machine {
			continue
		}
		rel := e.pm.ToLocal(r.Path)
		if !SafeRel(rel) || !e.cfg.Allowed(rel) || (only != nil && !only[rel]) {
			continue
		}
		get(r.Path, r.Scope).remote = r
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		e.syncEntry(ctx, k, entries[k])
	}
	return nil
}

func (e *engine) syncEntry(ctx context.Context, key string, en *entry) {
	lsha, ssha := "", ""
	var sver int64
	if en.local != nil {
		lsha = en.local.sha
	}
	if en.remote != nil {
		sver = en.remote.Version
		if !en.remote.Deleted {
			ssha = en.remote.SHA256
		}
	}
	base, known := e.state.Files[key]
	if lsha == ssha {
		if lsha != "" || en.remote != nil {
			e.state.Files[key] = Base{Version: sver, SHA: ssha}
		}
		return
	}
	localChanged := !known || lsha != base.SHA
	serverChanged := !known || sver != base.Version
	if !known {
		// First sync of this path here: a side that has nothing did not change.
		localChanged = lsha != ""
		serverChanged = ssha != ""
	}
	switch {
	case localChanged && !serverChanged:
		if e.opts.Mode.push() {
			e.push(ctx, key, en, sver)
		}
	case serverChanged && !localChanged:
		if e.opts.Mode.pull() {
			e.pull(ctx, key, en)
		}
	case lsha == "": // deleted here, changed there: keep the server's copy
		if e.opts.Mode.pull() {
			e.pull(ctx, key, en)
		}
	case ssha == "": // deleted there, changed here: keep ours
		if e.opts.Mode.push() {
			e.push(ctx, key, en, sver)
		}
	default:
		e.merge(ctx, key, en, base, known)
	}
}

func (e *engine) localRel(en *entry) string {
	if en.local != nil {
		return en.local.rel
	}
	return e.pm.ToLocal(en.path)
}

func (e *engine) push(ctx context.Context, key string, en *entry, ifMatch int64) {
	var content []byte
	verb := "push"
	if en.local != nil {
		content = en.local.content
		if content == nil {
			content = []byte{}
		}
	} else {
		verb = "delete (remote)"
	}
	e.logf("%s %s", verb, en.path)
	if e.opts.DryRun {
		return
	}
	res, err := e.cl.PutFile(ctx, e.store, en.path, en.scope, ifMatch, content)
	if errors.Is(err, ErrConflict) {
		e.rep.Conflicts++
		e.logf("conflict %s: changed on the server meanwhile, will merge on the next sync", en.path)
		return
	}
	if err != nil {
		e.fail(verb+" "+en.path, err)
		return
	}
	e.state.Files[key] = Base{Version: res.Version, SHA: res.SHA256}
	if content == nil {
		e.rep.Deleted++
	} else {
		e.rep.Pushed++
	}
}

func (e *engine) pull(ctx context.Context, key string, en *entry) {
	rel := e.localRel(en)
	abs := filepath.Join(e.dir, filepath.FromSlash(rel))
	if en.remote.Deleted {
		e.logf("delete (local) %s", rel)
		if !e.opts.DryRun {
			if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
				e.fail("delete "+rel, err)
				return
			}
			e.state.Files[key] = Base{Version: en.remote.Version}
			e.rep.Deleted++
		}
		return
	}
	e.logf("pull %s", rel)
	if e.opts.DryRun {
		return
	}
	data, err := e.cl.GetFile(ctx, e.store, en.path, en.scope, 0)
	if err != nil {
		e.fail("pull "+en.path, err)
		return
	}
	if sha(data) != en.remote.SHA256 {
		e.logf("skip %s: changed on the server during this sync", en.path)
		return
	}
	if err := writeAtomic(abs, e.rw.In(data), 0o644); err != nil {
		e.fail("write "+rel, err)
		return
	}
	e.state.Files[key] = Base{Version: en.remote.Version, SHA: en.remote.SHA256}
	e.rep.Pulled++
}

// merge handles a file changed on both sides since the last sync.
func (e *engine) merge(ctx context.Context, key string, en *entry, base Base, known bool) {
	rel := e.localRel(en)
	if e.opts.DryRun {
		e.logf("merge %s", rel)
		return
	}
	server, err := e.cl.GetFile(ctx, e.store, en.path, en.scope, 0)
	if err != nil {
		e.fail("merge "+en.path, err)
		return
	}
	if sha(server) != en.remote.SHA256 {
		e.logf("skip %s: changed on the server during this sync", en.path)
		return
	}
	var baseContent []byte
	if known && base.Version > 0 && base.SHA != "" {
		baseContent, err = e.cl.GetFile(ctx, e.store, en.path, en.scope, base.Version)
		if err != nil && !errors.Is(err, ErrNotFound) {
			e.fail("merge base "+en.path, err)
			return
		}
	}
	abs := filepath.Join(e.dir, filepath.FromSlash(rel))
	merged, ok := Merge(en.path, baseContent, server, en.local.content)
	if !ok {
		// No safe merge: the server copy takes the path, ours is kept beside it
		// (and syncs as a new file on the next run).
		ext := path.Ext(rel)
		conflictRel := strings.TrimSuffix(rel, ext) + ".conflict-" + e.cfg.Machine + "-" + time.Now().Format("20060102-150405") + ext
		e.logf("conflict %s: server copy kept, local copy saved as %s", rel, conflictRel)
		if err := writeAtomic(filepath.Join(e.dir, filepath.FromSlash(conflictRel)), e.rw.In(en.local.content), 0o644); err != nil {
			e.fail("save conflict copy "+conflictRel, err)
			return
		}
		if err := writeAtomic(abs, e.rw.In(server), 0o644); err != nil {
			e.fail("write "+rel, err)
			return
		}
		e.state.Files[key] = Base{Version: en.remote.Version, SHA: en.remote.SHA256}
		e.rep.Conflicts++
		return
	}
	e.logf("merge %s", rel)
	res, err := e.cl.PutFile(ctx, e.store, en.path, en.scope, en.remote.Version, merged)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			e.rep.Conflicts++
			e.logf("conflict %s: changed on the server meanwhile, will merge on the next sync", en.path)
			return
		}
		e.fail("push merge "+en.path, err)
		return
	}
	if err := writeAtomic(abs, e.rw.In(merged), 0o644); err != nil {
		e.fail("write "+rel, err)
		return
	}
	e.state.Files[key] = Base{Version: res.Version, SHA: res.SHA256}
	e.rep.Merged++
}

// ---- transcripts ----

type localTranscript struct {
	rel, abs, project string
	lines             []string // complete, normalised lines
	shas              []string
	partial           bool // file ends mid-line (Claude is writing it)
}

func (e *engine) readTranscript(rel, abs string) (*localTranscript, error) {
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	t := &localTranscript{rel: rel, abs: abs, project: e.pm.ProjectID(strings.Split(rel, "/")[1])}
	if i := bytes.LastIndexByte(b, '\n'); i < len(b)-1 {
		t.partial = true
		b = b[:i+1]
	}
	for _, l := range splitLines(b) {
		l = string(e.rw.Out([]byte(l)))
		t.lines = append(t.lines, l)
		t.shas = append(t.shas, sha([]byte(l)))
	}
	return t, nil
}

func (e *engine) syncTranscripts(ctx context.Context) error {
	local := map[string]*localTranscript{}
	err := e.walk(func(rel, abs string, size int64) {
		parts := strings.Split(rel, "/")
		if len(parts) != 3 || parts[0] != "projects" || !strings.HasSuffix(parts[2], ".jsonl") {
			return
		}
		t, err := e.readTranscript(rel, abs)
		if err != nil {
			e.fail("read "+rel, err)
			return
		}
		local[strings.TrimSuffix(parts[2], ".jsonl")] = t
	})
	if err != nil {
		return err
	}
	remote, err := e.cl.ListTranscripts(ctx, e.store)
	if err != nil {
		return err
	}
	rmap := map[string]api.TranscriptMeta{}
	for _, r := range remote {
		rmap[r.SessionID] = r
	}
	ids := make([]string, 0, len(local))
	for id := range local {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		t := local[id]
		r, ok := rmap[id]
		n, k := len(t.lines), r.Count
		switch {
		case !ok && n > 0:
			if e.opts.Mode.push() {
				e.uploadLines(ctx, id, t, 0, "")
			}
		case !ok:
		case n == k:
			if n > 0 && t.shas[n-1] != r.LastSHA {
				e.fork(ctx, id, t, rmap)
			}
		case n > k:
			if k > 0 && t.shas[k-1] != r.LastSHA {
				e.fork(ctx, id, t, rmap)
			} else if e.opts.Mode.push() {
				e.uploadLines(ctx, id, t, k, r.LastSHA)
			}
		default: // n < k
			if e.opts.Mode.pull() {
				if t.partial {
					e.logf("skip transcript %s: being written", id)
					continue
				}
				prev := ""
				if n > 0 {
					prev = t.shas[n-1]
				}
				if e.downloadLines(ctx, id, t.abs, n, prev, k) {
					e.fork(ctx, id, t, rmap)
				}
			}
		}
	}
	ownForks := map[string]bool{}
	for id := range local {
		ownForks[forkID(id, e.cfg.Machine)] = true
	}
	if !e.opts.Mode.pull() {
		return nil
	}
	for _, r := range remote {
		if _, ok := local[r.SessionID]; ok || ownForks[r.SessionID] || r.Count == 0 || !SafeRel(r.SessionID) || strings.Contains(r.SessionID, "/") {
			continue
		}
		dir := e.pm.LocalDir(r.ProjectID)
		if !SafeRel(dir) || strings.Contains(dir, "/") {
			continue
		}
		abs := filepath.Join(e.dir, "projects", dir, r.SessionID+".jsonl")
		e.downloadLines(ctx, r.SessionID, abs, 0, "", r.Count)
	}
	return nil
}

func (e *engine) diverged(id string) {
	e.rep.Diverged++
	e.logf("diverged transcript %s: this machine's copy differs from the server's", id)
}

// forkID derives a stable session id for this machine's fork of a session,
// so repeated runs keep appending to the same fork.
func forkID(session, machine string) string {
	h := sha256.Sum256([]byte("ccstore-fork\x00" + session + "\x00" + machine))
	b := h[:16]
	b[6] = b[6]&0x0f | 0x50 // version 5 style
	b[8] = b[8]&0x3f | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// fork handles a diverged transcript: the server keeps its history, and this
// machine's copy is uploaded as a new conversation (session id rewritten, as
// `claude --fork-session` would), so other machines can still read it. The
// local file is left untouched.
func (e *engine) fork(ctx context.Context, id string, t *localTranscript, rmap map[string]api.TranscriptMeta) {
	e.diverged(id)
	if !e.opts.Mode.push() || len(t.lines) == 0 {
		return
	}
	fid := forkID(id, e.cfg.Machine)
	ft := &localTranscript{rel: t.rel, abs: t.abs, project: t.project}
	for _, l := range t.lines {
		l = strings.ReplaceAll(l, `"`+id+`"`, `"`+fid+`"`) // the "sessionId" values
		ft.lines = append(ft.lines, l)
		ft.shas = append(ft.shas, sha([]byte(l)))
	}
	r, ok := rmap[fid]
	k := r.Count
	if ok && (k > len(ft.lines) || (k > 0 && ft.shas[k-1] != r.LastSHA)) {
		e.logf("fork %s of %s has diverged too, left as is", fid, id)
		return
	}
	if k == len(ft.lines) {
		return
	}
	e.logf("upload this machine's copy of %s as forked conversation %s", id, fid)
	e.uploadLines(ctx, fid, ft, k, r.LastSHA)
}

func (e *engine) uploadLines(ctx context.Context, id string, t *localTranscript, from int, prev string) {
	e.logf("push transcript %s (%d lines)", id, len(t.lines)-from)
	if e.opts.DryRun {
		return
	}
	for from < len(t.lines) {
		end, size := from, 0
		for end < len(t.lines) && end-from < chunkLines && (end == from || size+len(t.lines[end]) < chunkBytes) {
			size += len(t.lines[end])
			end++
		}
		_, err := e.cl.AppendTranscript(ctx, e.store, id, api.TranscriptAppend{
			ProjectID: t.project, From: from, PrevSHA: prev, Lines: t.lines[from:end]})
		if errors.Is(err, ErrConflict) {
			e.diverged(id)
			return
		}
		if err != nil {
			e.fail("push transcript "+id, err)
			return
		}
		e.rep.TranscriptLinesUp += end - from
		prev = t.shas[end-1]
		from = end
	}
}

// downloadLines appends server lines [from, to) to a local transcript. It
// reports whether the server refused because the histories diverged.
func (e *engine) downloadLines(ctx context.Context, id, abs string, from int, prev string, to int) (diverged bool) {
	e.logf("pull transcript %s (%d lines)", id, to-from)
	if e.opts.DryRun {
		return false
	}
	var buf bytes.Buffer
	got := 0
	for from+got < to {
		lines, err := e.cl.GetTranscript(ctx, e.store, id, from+got, prev)
		if errors.Is(err, ErrConflict) {
			return true
		}
		if err != nil {
			e.fail("pull transcript "+id, err)
			return false
		}
		if len(lines) == 0 {
			break
		}
		for _, l := range lines {
			buf.Write(e.rw.In([]byte(l)))
			buf.WriteByte('\n')
		}
		got += len(lines)
		prev = sha([]byte(lines[len(lines)-1]))
	}
	if got == 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		e.fail("pull transcript "+id, err)
		return false
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		e.fail("pull transcript "+id, err)
		return false
	}
	_, err = f.Write(buf.Bytes())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		e.fail("pull transcript "+id, err)
		return false
	}
	e.rep.TranscriptLinesDown += got
	return false
}
