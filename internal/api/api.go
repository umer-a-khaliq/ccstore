// Package api holds the JSON types shared by the ccstore server and client.
package api

import "time"

// StoreInfo describes a store the caller is a member of.
type StoreInfo struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"` // personal | team
	Role string `json:"role"` // reader | writer | admin
}

// WhoAmI is returned by GET /v1/whoami.
type WhoAmI struct {
	UserID  int64       `json:"user_id"`
	User    string      `json:"user"`
	Machine string      `json:"machine"`
	Stores  []StoreInfo `json:"stores"`
}

// FileMeta describes one synced file without its content.
type FileMeta struct {
	Path      string    `json:"path"`
	Scope     string    `json:"scope"`
	Version   int64     `json:"version"`
	SHA256    string    `json:"sha256"`
	Deleted   bool      `json:"deleted"`
	Size      int64     `json:"size"`
	Machine   string    `json:"machine,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// PutResult is returned after a successful file write or delete.
type PutResult struct {
	Version int64  `json:"version"`
	SHA256  string `json:"sha256"`
}

// Error is the body of every non-2xx response.
type Error struct {
	Error   string `json:"error"`
	Current int64  `json:"current,omitempty"` // on version conflicts: the server's version
	Holder  *Lease `json:"holder,omitempty"`  // on lease conflicts: who holds it
}

// Lease is a self-expiring lock. Kind "session" lets one Claude Code session
// continue a conversation; kind "file" guards a single edit of a synced file.
type Lease struct {
	Kind       string    `json:"kind"`
	Key        string    `json:"key"`
	Session    string    `json:"session"`
	User       string    `json:"user,omitempty"`
	Machine    string    `json:"machine,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// LeaseRequest is the body of POST /v1/stores/{store}/leases (acquire or renew).
type LeaseRequest struct {
	Kind       string `json:"kind"`
	Key        string `json:"key"`
	Session    string `json:"session"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// TranscriptMeta describes one session transcript held by the server.
type TranscriptMeta struct {
	SessionID string `json:"session_id"`
	ProjectID string `json:"project_id"`
	Count     int    `json:"count"`
	LastSHA   string `json:"last_sha"`
}

// TranscriptAppend is the body of POST /v1/stores/{store}/transcripts/{session}.
// Lines[i] is stored at sequence From+i. PrevSHA is the hash of line From-1
// (empty when From is 0), so the server can refuse a diverged history.
type TranscriptAppend struct {
	ProjectID string   `json:"project_id"`
	From      int      `json:"from"`
	PrevSHA   string   `json:"prev_sha"`
	Lines     []string `json:"lines"`
}

// TranscriptLines is returned by GET /v1/stores/{store}/transcripts/{session}.
type TranscriptLines struct {
	From  int      `json:"from"`
	Lines []string `json:"lines"`
}

// Project maps a logical project id to the local folder name a machine uses
// under ~/.claude/projects.
type Project struct {
	ProjectID string `json:"project_id"`
	Machine   string `json:"machine"`
	LocalDir  string `json:"local_dir"`
}
