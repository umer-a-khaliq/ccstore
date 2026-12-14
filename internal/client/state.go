package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Base is what a file looked like at the last sync: the server version and
// its content hash ("" when deleted).
type Base struct {
	Version int64  `json:"v"`
	SHA     string `json:"sha"`
}

// State is the per-store sync base, kept in <config dir>/state-<store>.json.
type State struct {
	Files map[string]Base `json:"files"` // key: scope + "\x00" + path
	path  string
}

func fileKey(scope, path string) string { return scope + "\x00" + path }

func LoadState(store int64) (*State, error) {
	s := &State{Files: map[string]Base{}, path: filepath.Join(ConfigDir(), "state-"+strconv.FormatInt(store, 10)+".json")}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	if s.Files == nil {
		s.Files = map[string]Base{}
	}
	return s, nil
}

func (s *State) Save() error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeAtomic(s.path, b, 0o600)
}

// ErrLocked means another ccstore sync holds the lock.
var ErrLocked = errors.New("another ccstore sync is running")

// Lock takes <config dir>/lock, waiting up to wait. A lock older than
// staleAfter is treated as left behind by a crashed run.
func Lock(wait time.Duration) (func(), error) {
	const staleAfter = 10 * time.Minute
	if err := os.MkdirAll(ConfigDir(), 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(ConfigDir(), "lock")
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
			f.Close()
			return func() { os.Remove(p) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > staleAfter {
			os.Remove(p)
			continue
		}
		if time.Now().After(deadline) {
			return nil, ErrLocked
		}
		time.Sleep(200 * time.Millisecond)
	}
}
