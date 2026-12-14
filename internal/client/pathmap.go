package client

import (
	"path"
	"strings"
	"unicode/utf8"
)

// MatchAny reports whether p matches one of the glob patterns.
func MatchAny(patterns []string, p string) bool {
	for _, pat := range patterns {
		if Match(pat, p) {
			return true
		}
	}
	return false
}

// Match is path.Match per segment, plus "**" for zero or more segments.
func Match(pattern, p string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(segs); i++ {
				if matchSegs(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

// EncodeDir turns a working directory into the folder name Claude Code uses
// under ~/.claude/projects: every character other than [A-Za-z0-9] becomes '-'.
func EncodeDir(dir string) string {
	b := []byte(dir)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

// PathMap converts between this machine's project folder names and logical
// project ids shared by all machines. Folders under the home directory get a
// "~" prefix (so /home/a/x and /Users/a/x meet); explicit links override that.
type PathMap struct {
	HomeEnc string            // EncodeDir(home)
	Links   map[string]string // project id -> local folder name
	rev     map[string]string
}

func NewPathMap(home string, links map[string]string) *PathMap {
	m := &PathMap{HomeEnc: EncodeDir(home), Links: links, rev: map[string]string{}}
	for pid, dir := range links {
		m.rev[dir] = pid
	}
	return m
}

// ProjectID maps a local folder name to a logical project id.
func (m *PathMap) ProjectID(dir string) string {
	if pid, ok := m.rev[dir]; ok {
		return pid
	}
	if m.HomeEnc != "" && strings.HasPrefix(dir, m.HomeEnc) {
		rest := dir[len(m.HomeEnc):]
		if rest == "" || rest[0] == '-' {
			return "~" + rest
		}
	}
	return dir
}

// LocalDir maps a logical project id to this machine's folder name.
func (m *PathMap) LocalDir(pid string) string {
	if dir, ok := m.Links[pid]; ok {
		return dir
	}
	if rest, ok := strings.CutPrefix(pid, "~"); ok {
		return m.HomeEnc + rest
	}
	return pid
}

// ToLogical maps a local relative path to the path stored on the server.
func (m *PathMap) ToLogical(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) >= 2 && parts[0] == "projects" {
		parts[1] = m.ProjectID(parts[1])
	}
	return strings.Join(parts, "/")
}

// ToLocal maps a server path to a local relative path.
func (m *PathMap) ToLocal(logical string) string {
	parts := strings.Split(logical, "/")
	if len(parts) >= 2 && parts[0] == "projects" {
		parts[1] = m.LocalDir(parts[1])
	}
	return strings.Join(parts, "/")
}

// SafeRel reports whether a server-supplied relative path stays inside the
// Claude dir.
func SafeRel(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, ":") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Tokens used in stored text. Any literal occurrence of tokenPrefix is escaped
// on the way out, so text that happens to contain a token (e.g. a doc about
// ccstore) survives the round trip unchanged.
const (
	tokenPrefix = "{{ccstore:"
	HomeToken   = tokenPrefix + "home}}"
	escToken    = tokenPrefix + "esc}}"
)

// Rewriter swaps the local home path for HomeToken in text going to the
// server, and back in text coming from it. Binary content passes unchanged.
type Rewriter struct{ Home string }

func (r Rewriter) Out(b []byte) []byte {
	if r.Home == "" || !utf8.Valid(b) {
		return b
	}
	return []byte(strings.NewReplacer(tokenPrefix, escToken, r.Home, HomeToken).Replace(string(b)))
}

func (r Rewriter) In(b []byte) []byte {
	if r.Home == "" || !utf8.Valid(b) {
		return b
	}
	return []byte(strings.NewReplacer(HomeToken, r.Home, escToken, tokenPrefix).Replace(string(b)))
}
