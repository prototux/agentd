package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Events are the hooks agentd installs.
var Events = []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Notification", "Stop"}

// toolEvents take a matcher.
var toolEvents = []string{"PreToolUse", "PostToolUse", "PermissionRequest"}

// relayMarker identifies agentd's entries: a command hook running "<…agentd…> hooks relay".
const relayMarker = " hooks relay"

// field is one key of a JSON object, kept in file order so an edit leaves the rest of the file as the
// owner wrote it.
type field struct {
	Key   string
	Value json.RawMessage
}

type object []field

func (o object) get(key string) (json.RawMessage, bool) {
	for _, f := range o {
		if f.Key == key {
			return f.Value, true
		}
	}
	return nil, false
}

func (o *object) set(key string, v json.RawMessage) {
	for i := range *o {
		if (*o)[i].Key == key {
			(*o)[i].Value = v
			return
		}
	}
	*o = append(*o, field{key, v})
}

func (o *object) del(key string) {
	*o = slices.DeleteFunc(*o, func(f field) bool { return f.Key == key })
}

func (o object) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.Value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func parseObject(data []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	var o object
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o = append(o, field{key, v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return o, nil
}

// hookEntry is one item of a matcher group's "hooks" list.
type hookEntry struct {
	Type    string `json:"type"`
	Command string `json:"command,omitempty"`
	Timeout int    `json:"timeout,omitempty"`
}

func isOurs(raw json.RawMessage) bool {
	var h hookEntry
	if json.Unmarshal(raw, &h) != nil || h.Type != "command" || !strings.Contains(h.Command, relayMarker) {
		return false
	}
	exe := strings.Fields(strings.Trim(strings.SplitN(h.Command, relayMarker, 2)[0], `'" `))
	return len(exe) > 0 && strings.Contains(filepath.Base(strings.Join(exe, " ")), "agentd")
}

// stripOurs removes agentd's entries from a hooks object, dropping matcher groups and events that only
// held ours. It reports which events had some.
func stripOurs(hooks object) (object, []string, error) {
	var found []string
	var out object
	for _, ev := range hooks {
		var groups []json.RawMessage
		if json.Unmarshal(ev.Value, &groups) != nil {
			out = append(out, ev) // not a list: not ours to judge
			continue
		}
		var kept []json.RawMessage
		had := false
		for _, g := range groups {
			grp, err := parseObject(g)
			if err != nil {
				kept = append(kept, g)
				continue
			}
			raw, _ := grp.get("hooks")
			var entries []json.RawMessage
			if json.Unmarshal(raw, &entries) != nil {
				kept = append(kept, g)
				continue
			}
			n := len(entries)
			entries = slices.DeleteFunc(entries, isOurs)
			if len(entries) == n {
				kept = append(kept, g)
				continue
			}
			had = true
			if len(entries) == 0 {
				continue
			}
			list, _ := marshal(entries)
			grp.set("hooks", list)
			b, _ := marshal(grp)
			kept = append(kept, b)
		}
		if had {
			found = append(found, ev.Key)
		}
		if had && len(kept) == 0 {
			continue
		}
		v, _ := marshal(kept)
		if !had {
			v = ev.Value
		}
		out = append(out, field{ev.Key, v})
	}
	return out, found, nil
}

// InstallOptions configure Install.
type InstallOptions struct {
	Settings string // settings.json path
	Command  string // the relay command line, without --timeout
	Wait     time.Duration
	Now      func() time.Time
}

// Result says what Install or Uninstall did.
type Result struct {
	Changed bool
	Backup  string   // copy of the file before the change ("" when unchanged or new)
	Events  []string // events with agentd entries before the change
}

// Install adds agentd's hooks to a settings file, replacing any it added before (idempotent). Other
// keys and hooks stay as they were. The file is backed up before it changes.
func Install(o InstallOptions) (Result, error) {
	if o.Command == "" || !strings.Contains(o.Command, relayMarker) {
		return Result{}, errors.New("install: the command must run agentd hooks relay")
	}
	wait := o.Wait
	if wait <= 0 {
		wait = DefaultWait
	}
	return edit(o.Settings, o.Now, func(hooks object) object {
		for _, ev := range Events {
			timeout := 10
			if ev == "PermissionRequest" {
				timeout = int(wait.Seconds()) + 15
			}
			entry, _ := marshal(hookEntry{Type: "command", Command: fmt.Sprintf("%s --timeout %d", o.Command, timeout-2), Timeout: timeout})
			grp := object{}
			if slices.Contains(toolEvents, ev) {
				grp.set("matcher", json.RawMessage(`"*"`))
			}
			grp.set("hooks", json.RawMessage("["+string(entry)+"]"))
			g, _ := marshal(grp)
			var groups []json.RawMessage
			if raw, ok := hooks.get(ev); ok {
				_ = json.Unmarshal(raw, &groups)
			}
			list, _ := marshal(append(groups, g))
			hooks.set(ev, list)
		}
		return hooks
	})
}

// Uninstall removes agentd's hooks and nothing else.
func Uninstall(path string, now func() time.Time) (Result, error) {
	return edit(path, now, func(hooks object) object { return hooks })
}

// Installed lists the events that have agentd entries.
func Installed(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	top, err := parseObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	raw, ok := top.get("hooks")
	if !ok {
		return nil, nil
	}
	hooks, err := parseObject(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: hooks: %w", path, err)
	}
	_, found, err := stripOurs(hooks)
	return found, err
}

// edit strips agentd's hooks, lets change add new ones, and writes the file back if it differs.
func edit(path string, now func() time.Time, change func(object) object) (Result, error) {
	if now == nil {
		now = time.Now
	}
	// A symlinked settings.json (a dotfile manager) is edited where it points, so the link stays.
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	data, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Result{}, err
	}
	mode := fs.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	top := object{}
	if len(bytes.TrimSpace(data)) > 0 {
		if top, err = parseObject(data); err != nil {
			return Result{}, fmt.Errorf("%s: %w (not changed)", path, err)
		}
	}
	hooks := object{}
	if raw, ok := top.get("hooks"); ok {
		if hooks, err = parseObject(raw); err != nil {
			return Result{}, fmt.Errorf("%s: hooks: %w (not changed)", path, err)
		}
	}
	hooks, found, err := stripOurs(hooks)
	if err != nil {
		return Result{}, err
	}
	hooks = change(hooks)
	if len(hooks) == 0 {
		top.del("hooks")
	} else {
		h, _ := marshal(hooks)
		top.set("hooks", h)
	}
	compact, _ := marshal(top)
	var out bytes.Buffer
	if err := json.Indent(&out, compact, "", indentOf(data)); err != nil {
		return Result{}, err
	}
	out.WriteByte('\n')
	res := Result{Events: found}
	if exists && sameJSON(data, out.Bytes()) {
		return res, nil
	}
	if !exists && len(hooks) == 0 {
		return res, nil // nothing to uninstall from a file that does not exist
	}
	if exists {
		res.Backup = fmt.Sprintf("%s.agentd-backup-%s", path, now().UTC().Format("20060102T150405Z"))
		if err := os.WriteFile(res.Backup, data, mode); err != nil {
			return Result{}, fmt.Errorf("backup: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Result{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-agentd-*")
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out.Bytes()); err != nil {
		tmp.Close()
		return Result{}, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return Result{}, err
	}
	if err := tmp.Close(); err != nil {
		return Result{}, err
	}
	// Claude Code may have written the file meanwhile: never replace a change we did not read.
	if cur, err := os.ReadFile(path); (err == nil) != exists || !bytes.Equal(cur, data) {
		return Result{}, fmt.Errorf("%s changed while agentd edited it; nothing written, run the command again", path)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return Result{}, err
	}
	res.Changed = true
	return res, nil
}

// indentOf guesses the indentation a file uses (two spaces by default).
func indentOf(data []byte) string {
	for _, line := range strings.Split(string(data), "\n")[1:] {
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed != "" && len(trimmed) < len(line) {
			return line[:len(line)-len(trimmed)]
		}
	}
	return "  "
}

// marshal is json.Marshal without HTML escaping: the owner's "&&" and "<" stay as written, and an
// edit that changes nothing compares equal to the file.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

func sameJSON(a, b []byte) bool {
	var x, y bytes.Buffer
	if json.Compact(&x, a) != nil || json.Compact(&y, b) != nil {
		return false
	}
	return bytes.Equal(x.Bytes(), y.Bytes())
}
