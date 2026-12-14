package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// editTools are the Claude Code tools that write files.
const editTools = "Edit|Write|MultiEdit|NotebookEdit"

type hookSpec struct{ command, matcher string }

// Hook commands ccstore installs into settings.json. They never print to
// stdout (SessionStart output would enter Claude's context).
var hookCommands = map[string]hookSpec{
	"SessionStart":     {command: "ccstore hook session-start"},
	"UserPromptSubmit": {command: "ccstore hook prompt"},
	"PreToolUse":       {command: "ccstore hook pre-edit", matcher: editTools},
	"PostToolUse":      {command: "ccstore hook post-edit", matcher: editTools},
	"Stop":             {command: "ccstore hook stop"},
	"SessionEnd":       {command: "ccstore hook session-end"},
}

func isOurs(cmd string) bool { return strings.HasPrefix(strings.TrimSpace(cmd), "ccstore ") }

// InstallHooks adds (or, with remove, strips) ccstore's hooks in the Claude
// dir's settings.json, keeping everything else.
func InstallHooks(claudeDir string, remove bool) (string, error) {
	p := filepath.Join(claudeDir, "settings.json")
	settings := map[string]any{}
	b, err := os.ReadFile(p)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return p, err
	default:
		if len(bytes.TrimSpace(b)) > 0 {
			d := json.NewDecoder(bytes.NewReader(b))
			d.UseNumber()
			if err := d.Decode(&settings); err != nil {
				return p, err
			}
		}
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for event, spec := range hookCommands {
		groups, _ := hooks[event].([]any)
		var kept []any
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				kept = append(kept, g)
				continue
			}
			inner, _ := gm["hooks"].([]any)
			var keepInner []any
			for _, h := range inner {
				hm, _ := h.(map[string]any)
				if c, _ := hm["command"].(string); hm != nil && isOurs(c) {
					continue
				}
				keepInner = append(keepInner, h)
			}
			if len(keepInner) > 0 {
				gm["hooks"] = keepInner
				kept = append(kept, gm)
			}
		}
		if !remove {
			group := map[string]any{"hooks": []any{
				map[string]any{"type": "command", "command": spec.command, "timeout": 30},
			}}
			if spec.matcher != "" {
				group["matcher"] = spec.matcher
			}
			kept = append(kept, group)
		}
		if len(kept) > 0 {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}
	if len(hooks) > 0 {
		settings["hooks"] = hooks
	} else {
		delete(settings, "hooks")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(settings); err != nil {
		return p, err
	}
	return p, writeAtomic(p, buf.Bytes(), 0o644)
}
