package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/umer-a-khaliq/ccstore/internal/api"
)

// Lease lifetimes. A session lease is renewed on every prompt, edit and
// response, so it only lapses after an hour of inactivity (or a crash). A
// file lease covers one edit and is released right after it.
const (
	SessionLeaseTTL = 60 * 60
	FileLeaseTTL    = 2 * 60
)

// HookInput is the JSON Claude Code passes to a hook on stdin (the fields
// ccstore uses).
type HookInput struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	HookEventName  string `json:"hook_event_name"`
	Source         string `json:"source"`
	ToolName       string `json:"tool_name"`
	ToolInput      struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	} `json:"tool_input"`
}

// HookResult tells the caller how to finish. Block means exit code 2 with
// Message on stderr: Claude Code then refuses the prompt (UserPromptSubmit)
// or the tool call (PreToolUse) and shows the message. Background, when set,
// is a ccstore command line to run detached.
type HookResult struct {
	Block      bool
	Message    string
	Background []string
}

// LeaseHolder names who holds a lease: the machine plus the Claude Code
// session id. The session id alone is not enough: a conversation resumed on a
// second machine keeps the same id.
func LeaseHolder(machine, session string) string { return machine + "/" + session }

// HookEvents are the `ccstore hook <event>` names.
var HookEvents = []string{"session-start", "prompt", "pre-edit", "post-edit", "stop", "session-end"}

type hookRunner struct {
	cfg   *Config
	in    HookInput
	log   io.Writer
	cl    *HTTP
	store int64
}

func (h *hookRunner) holder() string { return LeaseHolder(h.cfg.Machine, h.in.SessionID) }

func (h *hookRunner) logf(format string, a ...any) {
	fmt.Fprintf(h.log, format+"\n", a...)
}

// RunHook handles one Claude Code hook event. It fails open: any error is
// logged and the action is allowed, so an unreachable server never stops work.
func RunHook(ctx context.Context, cfg *Config, event string, in HookInput, log io.Writer) HookResult {
	h := &hookRunner{cfg: cfg, in: in, log: log}
	timeout := 3 * time.Second
	if event == "session-start" {
		timeout = 10 * time.Second
	}
	h.cl = NewHTTP(cfg, timeout)
	var res HookResult
	var err error
	switch event {
	case "prompt", "pre-edit", "post-edit":
		// Hooks run synchronously: after a network failure, skip the server
		// for a while rather than make every prompt and edit wait.
		if since, ok := offlineSince(); ok {
			h.logf("%s: server unreachable %s ago, skipped", event, since.Round(time.Second))
			return HookResult{}
		}
	}
	switch event {
	case "session-start":
		err = h.sessionStart(ctx)
	case "prompt":
		res, err = h.prompt(ctx)
	case "pre-edit":
		res, err = h.preEdit(ctx)
	case "post-edit":
		err = h.postEdit(ctx)
	case "stop":
		res.Background = []string{"push", "--hook"}
		if in.SessionID != "" {
			res.Background = append(res.Background, "--renew-session", in.SessionID)
		}
	case "session-end":
		res.Background = []string{"push", "--hook"}
		if in.SessionID != "" {
			res.Background = append(res.Background, "--release-session", in.SessionID)
		}
	default:
		err = fmt.Errorf("unknown hook event %q", event)
	}
	if err != nil {
		h.logf("%s: error (allowed anyway): %v", event, err)
		markOffline(err)
		return HookResult{Background: res.Background}
	}
	if event != "stop" && event != "session-end" {
		clearOffline()
	}
	if res.Block {
		h.logf("%s: blocked: %s", event, res.Message)
	}
	return res
}

// OfflineFor is how long hooks skip the server after a network failure.
const OfflineFor = 60 * time.Second

func offlinePath() string { return filepath.Join(ConfigDir(), "offline") }

func offlineSince() (time.Duration, bool) {
	fi, err := os.Stat(offlinePath())
	if err != nil {
		return 0, false
	}
	d := time.Since(fi.ModTime())
	return d, d < OfflineFor
}

// markOffline records a transport failure (not an HTTP error status).
func markOffline(err error) {
	var ue *url.Error
	if errors.As(err, &ue) {
		_ = os.WriteFile(offlinePath(), []byte(time.Now().Format(time.RFC3339)+"\n"), 0o600)
	}
}

func clearOffline() { _ = os.Remove(offlinePath()) }

// RenewSessionLease extends this machine's lease on a conversation. It is
// run by the background push the Stop hook starts.
func RenewSessionLease(ctx context.Context, cfg *Config, session string) error {
	h := &hookRunner{cfg: cfg, in: HookInput{SessionID: session}, log: io.Discard, cl: NewHTTP(cfg, 10*time.Second)}
	store, err := h.storeID(ctx)
	if err != nil {
		return err
	}
	_, err = h.cl.AcquireLease(ctx, store, api.LeaseRequest{Kind: "session", Key: session, Session: h.holder(), TTLSeconds: SessionLeaseTTL})
	return err
}

// storeID resolves the store once and caches it, so hooks skip /whoami.
func (h *hookRunner) storeID(ctx context.Context) (int64, error) {
	if h.store != 0 {
		return h.store, nil
	}
	if h.cfg.StoreID != 0 {
		h.store = h.cfg.StoreID
		return h.store, nil
	}
	cache := filepath.Join(ConfigDir(), "store-id")
	if b, err := os.ReadFile(cache); err == nil {
		if id, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && id > 0 {
			h.store = id
			return id, nil
		}
	}
	id, _, err := ResolveStore(ctx, h.cfg, h.cl)
	if err != nil {
		return 0, err
	}
	_ = writeAtomic(cache, []byte(strconv.FormatInt(id, 10)+"\n"), 0o600)
	h.store = id
	return id, nil
}

func (h *hookRunner) sessionStart(ctx context.Context) error {
	unlock, err := Lock(5 * time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	rep, err := Run(ctx, h.cfg, Options{Mode: ModePull, Timeout: 10 * time.Second, Log: h.log})
	if rep != nil {
		h.logf("session-start: %s", rep)
	}
	return err
}

func (h *hookRunner) renewSession(ctx context.Context) {
	if h.in.SessionID == "" {
		return
	}
	store, err := h.storeID(ctx)
	if err == nil {
		_, err = h.cl.AcquireLease(ctx, store, api.LeaseRequest{Kind: "session", Key: h.in.SessionID,
			Session: h.holder(), TTLSeconds: SessionLeaseTTL})
	}
	if err != nil {
		h.logf("renew session lease %s: %v", h.in.SessionID, err)
	}
}

func describe(l api.Lease) string {
	who := l.Machine
	if l.User != "" {
		who = l.User + " on " + l.Machine
	}
	return fmt.Sprintf("%s (since %s, lease expires %s)", who,
		l.AcquiredAt.Local().Format("15:04"), l.ExpiresAt.Local().Format("15:04"))
}

// prompt claims the conversation for this session (one writer at a time),
// then checks that no other machine has added to it since it was loaded here.
func (h *hookRunner) prompt(ctx context.Context) (HookResult, error) {
	sid := h.in.SessionID
	if sid == "" {
		return HookResult{}, nil
	}
	store, err := h.storeID(ctx)
	if err != nil {
		return HookResult{}, err
	}
	_, err = h.cl.AcquireLease(ctx, store, api.LeaseRequest{Kind: "session", Key: sid, Session: h.holder(), TTLSeconds: SessionLeaseTTL})
	var held *LeaseHeldError
	if errors.As(err, &held) {
		return HookResult{Block: true, Message: fmt.Sprintf(
			"ccstore: this conversation is active on %s. You can read it, but not continue it here at the same time.\n"+
				"Continue it as a new conversation with: claude --resume %s --fork-session\n"+
				"If that session is gone, free it with: ccstore lease break session %s",
			describe(held.Holder), sid, sid)}, nil
	}
	if err != nil {
		return HookResult{}, err
	}
	return h.checkBehind(ctx, store)
}

// checkBehind blocks the prompt when the server holds newer lines of this
// conversation than the local file Claude Code loaded.
func (h *hookRunner) checkBehind(ctx context.Context, store int64) (HookResult, error) {
	sid := h.in.SessionID
	path := h.in.TranscriptPath
	if path == "" {
		return HookResult{}, nil
	}
	home, _ := os.UserHomeDir()
	e := &engine{rw: Rewriter{Home: home}, pm: NewPathMap(home, nil)}
	var lines, shas []string
	if _, err := os.Stat(path); err == nil {
		t, err := e.readTranscript("projects/x/"+filepath.Base(path), path)
		if err != nil {
			return HookResult{}, err
		}
		lines, shas = t.lines, t.shas
	}
	metas, err := h.cl.ListTranscripts(ctx, store)
	if err != nil {
		return HookResult{}, err
	}
	var remote *api.TranscriptMeta
	for i := range metas {
		if metas[i].SessionID == sid {
			remote = &metas[i]
		}
	}
	n := len(lines)
	if remote == nil || remote.Count <= n {
		return HookResult{}, nil // the server has nothing newer
	}
	prev := ""
	if n > 0 {
		prev = shas[n-1]
	}
	newer, err := h.cl.GetTranscript(ctx, store, sid, n, prev)
	if errors.Is(err, ErrConflict) {
		h.logf("prompt: %s diverged from the server; continuing (it will be uploaded as a fork)", sid)
		return HookResult{}, nil
	}
	if err != nil || len(newer) == 0 {
		return HookResult{}, err
	}
	return HookResult{Block: true, Message: fmt.Sprintf(
		"ccstore: this conversation has %d newer entries from another machine that this session has not loaded.\n"+
			"Exit, then run: ccstore pull && claude --resume %s", remote.Count-n, sid)}, nil
}

// editTarget maps the tool's file to a synced path, or "" when ccstore does
// not sync it (no network calls are made for those).
func (h *hookRunner) editTarget() (rel string) {
	p := h.in.ToolInput.FilePath
	if p == "" {
		p = h.in.ToolInput.NotebookPath
	}
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	dir, err := filepath.Abs(h.cfg.Dir())
	if err != nil {
		return ""
	}
	r, err := filepath.Rel(dir, filepath.Clean(p))
	if err != nil || r == "." || strings.HasPrefix(r, "..") {
		return ""
	}
	r = filepath.ToSlash(r)
	if !h.cfg.Allowed(r) {
		return ""
	}
	return r
}

func (h *hookRunner) fileKey(rel string) string {
	home, _ := os.UserHomeDir()
	return h.cfg.Scope(rel) + ":" + NewPathMap(home, nil).ToLogical(rel)
}

func fileSHA(abs string) string {
	b, err := os.ReadFile(abs)
	if err != nil {
		return ""
	}
	return sha(b)
}

// preEdit locks the file for this session and makes sure the local copy is
// current before Claude writes it (read before write).
func (h *hookRunner) preEdit(ctx context.Context) (HookResult, error) {
	rel := h.editTarget()
	if rel == "" || h.in.SessionID == "" {
		return HookResult{}, nil
	}
	store, err := h.storeID(ctx)
	if err != nil {
		return HookResult{}, err
	}
	_, err = h.cl.AcquireLease(ctx, store, api.LeaseRequest{Kind: "file", Key: h.fileKey(rel),
		Session: h.holder(), TTLSeconds: FileLeaseTTL})
	var held *LeaseHeldError
	if errors.As(err, &held) {
		return HookResult{Block: true, Message: fmt.Sprintf(
			"ccstore: %s is being edited by %s. Wait a moment, read it again, then retry.", rel, describe(held.Holder))}, nil
	}
	if err != nil {
		return HookResult{}, err
	}
	h.renewSession(ctx)

	unlock, err := Lock(3 * time.Second)
	if err != nil {
		return HookResult{}, err
	}
	defer unlock()
	abs := filepath.Join(h.cfg.Dir(), filepath.FromSlash(rel))
	before := fileSHA(abs)
	rep, err := runStore(ctx, h.cfg, Options{Mode: ModePull, Timeout: 5 * time.Second, Log: h.log, Only: []string{rel}}, h.cl, store)
	if err != nil {
		return HookResult{}, err
	}
	if after := fileSHA(abs); after != before {
		h.logf("pre-edit %s: %s", rel, rep)
		return HookResult{Block: true, Message: fmt.Sprintf(
			"ccstore: %s was just updated from the server (it changed on another machine). Read it again, then redo the edit.", rel)}, nil
	}
	return HookResult{}, nil
}

// postEdit uploads the edited file at once and releases its lease.
func (h *hookRunner) postEdit(ctx context.Context) error {
	rel := h.editTarget()
	if rel == "" || h.in.SessionID == "" {
		return nil
	}
	store, err := h.storeID(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if err := h.cl.ReleaseLeases(ctx, store, h.holder(), "file", h.fileKey(rel), false); err != nil {
			h.logf("post-edit: release %s: %v", rel, err)
		}
	}()
	unlock, err := Lock(10 * time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	rep, err := runStore(ctx, h.cfg, Options{Mode: ModePush, Timeout: 5 * time.Second, Log: h.log, Only: []string{rel}}, h.cl, store)
	if rep != nil {
		h.logf("post-edit %s: %s", rel, rep)
	}
	return err
}

// ParseHookInput decodes the hook's stdin; an empty or bad payload yields a
// zero input (the hook then does as little as it can).
func ParseHookInput(r io.Reader) HookInput {
	var in HookInput
	b, _ := io.ReadAll(io.LimitReader(r, 1<<20))
	_ = json.Unmarshal(b, &in)
	return in
}
