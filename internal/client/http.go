package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/umer-a-khaliq/ccstore/internal/api"
)

// ErrConflict is returned for HTTP 409 (version conflict or diverged transcript).
var ErrConflict = errors.New("conflict")

// ErrNotFound is returned for HTTP 404.
var ErrNotFound = errors.New("not found")

// HTTP talks to a ccstore server.
type HTTP struct {
	Base  string
	Token string
	C     *http.Client
}

func NewHTTP(cfg *Config, timeout time.Duration) *HTTP {
	return &HTTP{Base: strings.TrimRight(cfg.Server, "/"), Token: cfg.Token, C: &http.Client{Timeout: timeout}}
}

func (h *HTTP) do(ctx context.Context, method, path string, q url.Values, hdr map[string]string, body []byte) (*http.Response, []byte, error) {
	u := h.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := h.C.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 300 {
		var e api.Error
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		switch resp.StatusCode {
		case http.StatusConflict:
			return resp, data, fmt.Errorf("%w: %s", ErrConflict, e.Error)
		case http.StatusNotFound:
			return resp, data, fmt.Errorf("%w: %s %s", ErrNotFound, method, path)
		}
		return resp, data, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, e.Error)
	}
	return resp, data, nil
}

func (h *HTTP) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	_, data, err := h.do(ctx, http.MethodGet, path, q, nil, nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func storePath(store int64, rest string) string {
	return "/v1/stores/" + strconv.FormatInt(store, 10) + rest
}

func (h *HTTP) WhoAmI(ctx context.Context) (api.WhoAmI, error) {
	var w api.WhoAmI
	err := h.getJSON(ctx, "/v1/whoami", nil, &w)
	return w, err
}

func (h *HTTP) ListFiles(ctx context.Context, store int64) ([]api.FileMeta, error) {
	var out []api.FileMeta
	err := h.getJSON(ctx, storePath(store, "/files"), nil, &out)
	return out, err
}

// GetFile fetches a file's content; version 0 = current.
func (h *HTTP) GetFile(ctx context.Context, store int64, path, scope string, version int64) ([]byte, error) {
	q := url.Values{"path": {path}, "scope": {scope}}
	if version > 0 {
		q.Set("version", strconv.FormatInt(version, 10))
	}
	_, data, err := h.do(ctx, http.MethodGet, storePath(store, "/file"), q, nil, nil)
	return data, err
}

// PutFile uploads content (or deletes, when content is nil) if the server is at ifMatch.
func (h *HTTP) PutFile(ctx context.Context, store int64, path, scope string, ifMatch int64, content []byte) (api.PutResult, error) {
	method := http.MethodPut
	hdr := map[string]string{"If-Match": strconv.FormatInt(ifMatch, 10)}
	if content == nil {
		method = http.MethodDelete
	} else {
		hdr["X-Sha256"] = sha(content)
		hdr["Content-Type"] = "application/octet-stream"
	}
	var res api.PutResult
	_, data, err := h.do(ctx, method, storePath(store, "/file"), url.Values{"path": {path}, "scope": {scope}}, hdr, content)
	if err != nil {
		return res, err
	}
	return res, json.Unmarshal(data, &res)
}

func (h *HTTP) ListTranscripts(ctx context.Context, store int64) ([]api.TranscriptMeta, error) {
	var out []api.TranscriptMeta
	err := h.getJSON(ctx, storePath(store, "/transcripts"), nil, &out)
	return out, err
}

func (h *HTTP) GetTranscript(ctx context.Context, store int64, session string, from int, prevSHA string) ([]string, error) {
	var out api.TranscriptLines
	q := url.Values{"from": {strconv.Itoa(from)}, "prev_sha": {prevSHA}}
	err := h.getJSON(ctx, storePath(store, "/transcripts/"+url.PathEscape(session)), q, &out)
	return out.Lines, err
}

func (h *HTTP) AppendTranscript(ctx context.Context, store int64, session string, req api.TranscriptAppend) (api.TranscriptMeta, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return api.TranscriptMeta{}, err
	}
	var out api.TranscriptMeta
	_, data, err := h.do(ctx, http.MethodPost, storePath(store, "/transcripts/"+url.PathEscape(session)), nil,
		map[string]string{"Content-Type": "application/json"}, body)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(data, &out)
}

func (h *HTTP) ListProjects(ctx context.Context, store int64) ([]api.Project, error) {
	var out []api.Project
	err := h.getJSON(ctx, storePath(store, "/projects"), nil, &out)
	return out, err
}

func (h *HTTP) PutProject(ctx context.Context, store int64, p api.Project) error {
	body, _ := json.Marshal(p)
	_, _, err := h.do(ctx, http.MethodPut, storePath(store, "/projects"), nil, map[string]string{"Content-Type": "application/json"}, body)
	return err
}

// LeaseHeldError reports who holds a lease we could not take.
type LeaseHeldError struct{ Holder api.Lease }

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("held by %s on %s (session %s)", e.Holder.User, e.Holder.Machine, e.Holder.Session)
}

// AcquireLease takes or renews a lease; *LeaseHeldError if someone else has it.
func (h *HTTP) AcquireLease(ctx context.Context, store int64, req api.LeaseRequest) (api.Lease, error) {
	body, _ := json.Marshal(req)
	var l api.Lease
	_, data, err := h.do(ctx, http.MethodPost, storePath(store, "/leases"), nil, map[string]string{"Content-Type": "application/json"}, body)
	if errors.Is(err, ErrConflict) {
		var e api.Error
		if json.Unmarshal(data, &e) == nil && e.Holder != nil {
			return l, &LeaseHeldError{Holder: *e.Holder}
		}
	}
	if err != nil {
		return l, err
	}
	return l, json.Unmarshal(data, &l)
}

func (h *HTTP) ListLeases(ctx context.Context, store int64) ([]api.Lease, error) {
	var out []api.Lease
	err := h.getJSON(ctx, storePath(store, "/leases"), nil, &out)
	return out, err
}

// ReleaseLeases drops leases held by session (kind/key empty = all of them).
// With force, drops kind/key whoever holds it.
func (h *HTTP) ReleaseLeases(ctx context.Context, store int64, session, kind, key string, force bool) error {
	q := url.Values{"session": {session}}
	if kind != "" {
		q.Set("kind", kind)
		q.Set("key", key)
	}
	if force {
		q.Set("force", "true")
	}
	_, _, err := h.do(ctx, http.MethodDelete, storePath(store, "/leases"), q, nil, nil)
	return err
}
