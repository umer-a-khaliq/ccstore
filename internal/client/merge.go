package client

import (
	"bytes"
	"encoding/json"
	"path"
	"reflect"
	"sort"
	"strings"
)

// Merge combines a file changed on both sides. ok=false means there is no
// safe automatic merge and the caller keeps both copies.
//   - *.jsonl: union of lines (history is append-only), sorted by "timestamp" when every line has one.
//   - *.json: 3-way merge of objects, key by key; the local side wins a key both sides changed.
func Merge(name string, base, server, local []byte) ([]byte, bool) {
	switch path.Ext(name) {
	case ".jsonl":
		return mergeLines(server, local), true
	case ".json":
		return mergeJSON(base, server, local)
	}
	return nil, false
}

func splitLines(b []byte) []string {
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func mergeLines(server, local []byte) []byte {
	seen := map[string]bool{}
	var out []string
	for _, l := range append(splitLines(server), splitLines(local)...) {
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	ts := make([]float64, len(out))
	sortable := true
	for i, l := range out {
		var v struct {
			Timestamp *float64 `json:"timestamp"`
		}
		if json.Unmarshal([]byte(l), &v) != nil || v.Timestamp == nil {
			sortable = false
			break
		}
		ts[i] = *v.Timestamp
	}
	if sortable {
		idx := make([]int, len(out))
		for i := range idx {
			idx[i] = i
		}
		sort.SliceStable(idx, func(a, b int) bool { return ts[idx[a]] < ts[idx[b]] })
		sorted := make([]string, len(out))
		for i, j := range idx {
			sorted[i] = out[j]
		}
		out = sorted
	}
	if len(out) == 0 {
		return nil
	}
	return []byte(strings.Join(out, "\n") + "\n")
}

func decodeObject(b []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, true
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	if d.Decode(&m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func mergeJSON(base, server, local []byte) ([]byte, bool) {
	b, ok1 := decodeObject(base)
	s, ok2 := decodeObject(server)
	l, ok3 := decodeObject(local)
	if !ok1 || !ok2 || !ok3 {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(merge3(b, s, l)); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

func merge3(base, server, local map[string]any) map[string]any {
	out := make(map[string]any, len(server))
	for k, v := range server {
		out[k] = v
	}
	keys := map[string]bool{}
	for k := range local {
		keys[k] = true
	}
	for k := range base {
		keys[k] = true
	}
	for k := range keys {
		bv, bok := base[k]
		lv, lok := local[k]
		sv, sok := server[k]
		if lok == bok && reflect.DeepEqual(lv, bv) {
			continue // local didn't touch it: keep the server's
		}
		serverChanged := sok != bok || !reflect.DeepEqual(sv, bv)
		lm, lIsMap := lv.(map[string]any)
		sm, sIsMap := sv.(map[string]any)
		if serverChanged && lIsMap && sIsMap {
			bm, _ := bv.(map[string]any)
			out[k] = merge3(bm, sm, lm)
			continue
		}
		if lok {
			out[k] = lv
		} else {
			delete(out, k)
		}
	}
	return out
}
