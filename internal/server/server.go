// Package server is ccstore's HTTP API.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/umer-a-khaliq/ccstore/internal/api"
	"github.com/umer-a-khaliq/ccstore/internal/db"
)

// MaxBody caps a request body (one file or one transcript chunk).
const MaxBody = 64 << 20

// MaxLinesPerGet caps the lines returned by one transcript read.
const MaxLinesPerGet = 5000

type Server struct {
	DB  *db.DB
	Log *slog.Logger
}

type ctxKey struct{}

func principal(r *http.Request) *db.Principal { return r.Context().Value(ctxKey{}).(*db.Principal) }

// Handler returns the routed API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.DB.Pool.Ping(r.Context()); err != nil {
			writeErr(w, http.StatusServiceUnavailable, "database unreachable")
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /v1/whoami", s.auth(s.whoami))
	mux.Handle("GET /v1/stores/{store}/files", s.store("reader", s.listFiles))
	mux.Handle("GET /v1/stores/{store}/file", s.store("reader", s.getFile))
	mux.Handle("PUT /v1/stores/{store}/file", s.store("writer", s.putFile))
	mux.Handle("DELETE /v1/stores/{store}/file", s.store("writer", s.putFile))
	mux.Handle("GET /v1/stores/{store}/transcripts", s.store("reader", s.listTranscripts))
	mux.Handle("GET /v1/stores/{store}/transcripts/{session}", s.store("reader", s.getTranscript))
	mux.Handle("POST /v1/stores/{store}/transcripts/{session}", s.store("writer", s.appendTranscript))
	mux.Handle("GET /v1/stores/{store}/projects", s.store("reader", s.listProjects))
	mux.Handle("PUT /v1/stores/{store}/projects", s.store("writer", s.putProject))
	mux.Handle("GET /v1/stores/{store}/leases", s.store("reader", s.listLeases))
	mux.Handle("POST /v1/stores/{store}/leases", s.store("writer", s.acquireLease))
	mux.Handle("DELETE /v1/stores/{store}/leases", s.store("writer", s.releaseLeases))
	return s.logRequests(mux)
}

func (s *Server) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(sw, r)
		s.Log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "ms", time.Since(start).Milliseconds())
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) { w.status = code; w.ResponseWriter.WriteHeader(code) }

func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || tok == "" {
			writeErr(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		p, err := s.DB.Authenticate(r.Context(), tok)
		if errors.Is(err, db.ErrNotFound) {
			writeErr(w, http.StatusUnauthorized, "invalid or revoked token")
			return
		}
		if err != nil {
			s.internal(w, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, p)))
	})
}

var roleRank = map[string]int{"reader": 1, "writer": 2, "admin": 3}

// store authenticates, then checks the caller's role in {store}. RLS enforces
// the same rule again inside the database.
func (s *Server) store(minRole string, next func(http.ResponseWriter, *http.Request, int64)) http.Handler {
	return s.auth(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("store"), 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad store id")
			return
		}
		role, err := s.DB.Role(r.Context(), principal(r).UserID, id)
		if err != nil {
			s.internal(w, err)
			return
		}
		if roleRank[role] < roleRank[minRole] {
			writeErr(w, http.StatusForbidden, "no "+minRole+" access to this store")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxBody)
		next(w, r, id)
	})
}

func (s *Server) whoami(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	stores, err := s.DB.Stores(r.Context(), p.UserID)
	if err != nil {
		s.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.WhoAmI{UserID: p.UserID, User: p.User, Machine: p.Machine, Stores: stores})
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request, store int64) {
	var out []api.FileMeta
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		out, err = db.ListFiles(r.Context(), tx, store)
		return
	})
	s.reply(w, out, err)
}

func fileParams(r *http.Request) (path, scope string, ok bool) {
	path = r.URL.Query().Get("path")
	scope = r.URL.Query().Get("scope")
	if scope == "" {
		scope = "global"
	}
	return path, scope, validPath(path) && (scope == "global" || strings.HasPrefix(scope, "machine:"))
}

// validPath accepts relative, slash-separated paths without . or .. segments.
func validPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func (s *Server) getFile(w http.ResponseWriter, r *http.Request, store int64) {
	path, scope, ok := fileParams(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad path or scope")
		return
	}
	version, _ := strconv.ParseInt(r.URL.Query().Get("version"), 10, 64)
	var meta api.FileMeta
	var content []byte
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		meta, content, err = db.GetFile(r.Context(), tx, store, path, scope, version)
		return
	})
	if err != nil {
		s.reply(w, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Version", strconv.FormatInt(meta.Version, 10))
	w.Header().Set("X-Sha256", meta.SHA256)
	w.Header().Set("X-Deleted", strconv.FormatBool(meta.Deleted))
	_, _ = w.Write(content)
}

func (s *Server) putFile(w http.ResponseWriter, r *http.Request, store int64) {
	path, scope, ok := fileParams(r)
	if !ok {
		writeErr(w, http.StatusBadRequest, "bad path or scope")
		return
	}
	ifMatch, err := strconv.ParseInt(r.Header.Get("If-Match"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusPreconditionRequired, "If-Match: <version> header required (0 for a new file)")
		return
	}
	deleted := r.Method == http.MethodDelete
	var content []byte
	if !deleted {
		if content, err = io.ReadAll(r.Body); err != nil {
			writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		if want := r.Header.Get("X-Sha256"); want != "" && want != db.SHA256Hex(content) {
			writeErr(w, http.StatusBadRequest, "body does not match X-Sha256")
			return
		}
	}
	p := principal(r)
	var res api.PutResult
	err = s.DB.AsUser(r.Context(), p.UserID, func(tx pgx.Tx) (err error) {
		res, err = db.PutFile(r.Context(), tx, store, path, scope, ifMatch, content, deleted, p.UserID, p.Machine)
		return
	})
	s.reply(w, res, err)
}

func (s *Server) listTranscripts(w http.ResponseWriter, r *http.Request, store int64) {
	var out []api.TranscriptMeta
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		out, err = db.ListTranscripts(r.Context(), tx, store)
		return
	})
	s.reply(w, out, err)
}

func (s *Server) getTranscript(w http.ResponseWriter, r *http.Request, store int64) {
	session := r.PathValue("session")
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	if from < 0 || !validPath(session) {
		writeErr(w, http.StatusBadRequest, "bad session or from")
		return
	}
	var lines []string
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		lines, err = db.GetTranscript(r.Context(), tx, store, session, from, r.URL.Query().Get("prev_sha"), MaxLinesPerGet)
		return
	})
	s.reply(w, api.TranscriptLines{From: from, Lines: lines}, err)
}

func (s *Server) appendTranscript(w http.ResponseWriter, r *http.Request, store int64) {
	session := r.PathValue("session")
	var req api.TranscriptAppend
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.From < 0 || !validPath(session) || req.ProjectID == "" {
		writeErr(w, http.StatusBadRequest, "bad transcript append")
		return
	}
	var meta api.TranscriptMeta
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		meta, err = db.AppendTranscript(r.Context(), tx, store, session, req)
		return
	})
	s.reply(w, meta, err)
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request, store int64) {
	var out []api.Project
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		out, err = db.ListProjects(r.Context(), tx, store)
		return
	})
	s.reply(w, out, err)
}

func (s *Server) putProject(w http.ResponseWriter, r *http.Request, store int64) {
	var p api.Project
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ProjectID == "" || p.Machine == "" {
		writeErr(w, http.StatusBadRequest, "bad project mapping")
		return
	}
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) error {
		return db.PutProject(r.Context(), tx, store, p)
	})
	s.reply(w, p, err)
}

const maxLeaseTTL = 24 * 60 * 60

func validKind(k string) bool { return k == "session" || k == "file" }

func (s *Server) listLeases(w http.ResponseWriter, r *http.Request, store int64) {
	var out []api.Lease
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		out, err = db.ListLeases(r.Context(), tx, store)
		return
	})
	s.reply(w, out, err)
}

func (s *Server) acquireLease(w http.ResponseWriter, r *http.Request, store int64) {
	var req api.LeaseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validKind(req.Kind) || req.Key == "" ||
		req.Session == "" || req.TTLSeconds < 1 || req.TTLSeconds > maxLeaseTTL {
		writeErr(w, http.StatusBadRequest, "bad lease request")
		return
	}
	p := principal(r)
	var l api.Lease
	err := s.DB.AsUser(r.Context(), p.UserID, func(tx pgx.Tx) (err error) {
		l, err = db.AcquireLease(r.Context(), tx, store, req, p.UserID, p.Machine)
		return
	})
	if err == nil {
		l.User = p.User
	}
	s.reply(w, l, err)
}

func (s *Server) releaseLeases(w http.ResponseWriter, r *http.Request, store int64) {
	q := r.URL.Query()
	session, kind, key, force := q.Get("session"), q.Get("kind"), q.Get("key"), q.Get("force") == "true"
	if (kind != "" && (!validKind(kind) || key == "")) || (force && kind == "") || (!force && session == "") {
		writeErr(w, http.StatusBadRequest, "bad lease release")
		return
	}
	var n int64
	err := s.DB.AsUser(r.Context(), principal(r).UserID, func(tx pgx.Tx) (err error) {
		n, err = db.ReleaseLeases(r.Context(), tx, store, session, kind, key, force)
		return
	})
	s.reply(w, map[string]int64{"released": n}, err)
}

func (s *Server) reply(w http.ResponseWriter, v any, err error) {
	var ce *db.ConflictError
	var le *db.LeaseHeldError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.As(err, &le):
		writeJSON(w, http.StatusConflict, api.Error{Error: "lease held", Holder: &le.Holder})
	case errors.As(err, &ce):
		writeJSON(w, http.StatusConflict, api.Error{Error: ce.Error(), Current: ce.Current})
	case errors.Is(err, db.ErrDiverged):
		writeErr(w, http.StatusConflict, "diverged")
	case errors.Is(err, db.ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	default:
		s.internal(w, err)
	}
}

func (s *Server) internal(w http.ResponseWriter, err error) {
	s.Log.Error("internal error", "err", err)
	writeErr(w, http.StatusInternalServerError, "internal error")
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.Error{Error: msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
