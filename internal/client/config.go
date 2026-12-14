package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultInclude lists the paths under ~/.claude that sync as whole files.
// Transcripts (projects/*/*.jsonl) sync separately, line by line.
var DefaultInclude = []string{
	"CLAUDE*.md",
	"settings.json",
	"keybindings.json",
	"history.jsonl",
	"agents/**",
	"commands/**",
	"output-styles/**",
	"plans/**",
	"skills/**",
	"projects/*/memory/**",
}

// DefaultExclude always wins over Include. Credentials and machine-local
// settings never leave the machine.
var DefaultExclude = []string{
	".credentials.json",
	"settings.local.json",
	"skills/synced/**", // managed by claude.ai
	"**/.git/**",
	"**/node_modules/**",
	"**/__pycache__/**",
	"**/.env",
	"**/.env.*",
	"**/*.pem",
	"**/*.key",
	"**/.ccstore-tmp-*",
}

// Config is the client configuration, kept in <config dir>/config.json.
type Config struct {
	Server        string   `json:"server"`
	Token         string   `json:"token"`
	Machine       string   `json:"machine"`
	StoreID       int64    `json:"store_id,omitempty"`   // default: the user's personal store
	ClaudeDir     string   `json:"claude_dir,omitempty"` // default: $CLAUDE_CONFIG_DIR or ~/.claude
	Include       []string `json:"include,omitempty"`
	Exclude       []string `json:"exclude,omitempty"` // added to DefaultExclude
	MachineScoped []string `json:"machine_scoped,omitempty"`
	NoTranscripts bool     `json:"no_transcripts,omitempty"`
}

// ConfigDir is $CCSTORE_CONFIG_DIR, or ccstore under the OS config dir.
func ConfigDir() string {
	if d := os.Getenv("CCSTORE_CONFIG_DIR"); d != "" {
		return d
	}
	d, err := os.UserConfigDir()
	if err != nil {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, ".config")
	}
	return filepath.Join(d, "ccstore")
}

func configPath() string { return filepath.Join(ConfigDir(), "config.json") }

// LoadConfig reads the config file.
func LoadConfig() (*Config, error) {
	b, err := os.ReadFile(configPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("not logged in: run `ccstore login --server URL --token TOKEN` first")
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", configPath(), err)
	}
	return &c, nil
}

// Save writes the config with owner-only permissions (it holds the token).
func (c *Config) Save() error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(ConfigDir(), 0o700); err != nil {
		return err
	}
	return writeAtomic(configPath(), append(b, '\n'), 0o600)
}

// Dir is the Claude Code config dir to sync.
func (c *Config) Dir() string {
	if c.ClaudeDir != "" {
		return c.ClaudeDir
	}
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

func (c *Config) include() []string {
	if len(c.Include) > 0 {
		return c.Include
	}
	return DefaultInclude
}

// Allowed reports whether a local relative path (slash-separated) syncs as a file.
func (c *Config) Allowed(rel string) bool {
	return MatchAny(c.include(), rel) && !MatchAny(DefaultExclude, rel) && !MatchAny(c.Exclude, rel)
}

// Scope returns the scope a local relative path is stored under.
func (c *Config) Scope(rel string) string {
	if MatchAny(c.MachineScoped, rel) {
		return "machine:" + c.Machine
	}
	return "global"
}

// writeAtomic writes via a temp file in the same dir and renames it into place.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ccstore-tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck // gone after a successful rename
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
