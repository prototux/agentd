// Package codex is an EXPERIMENTAL adapter for the Codex CLI (owner decision 2026-11-23: "working in theory
// only"). Codex is not installed where it was written, so everything here follows the protocol reference
// docs/protocols/codex.md (official docs and source, never run against a real Codex) and is tested only
// against fixtures written from those docs and a fake app-server (internal/testutil/fakecodex).
//
// Files: rollouts under $CODEX_HOME/sessions/YYYY/MM/DD/rollout-<ts>-<threadId>.jsonl give discovery,
// following, history and raw records (§3-§5); liveness comes from Codex's per-thread writer lock seen in
// /proc/locks (live.go, §6.2); hosted sessions are a "codex app-server" child over stdio JSON-RPC
// (host.go, §7, §9); an embedded TUI in tmux is driven by keys (§11). Sessions on Codex's shared
// app-server daemon are watch-only until the owner decides how agentd may use the daemon (§13).
package codex

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// Name is the provider name.
const Name = "codex"

const (
	headBytes  = 1 << 20 // session_meta can carry long base instructions
	headLines  = 210     // Codex's own preview scan: 10 head records + 200 for the first user message (§4)
	tailBytes  = 256 << 10
	titleLen   = 64
	maxOutput  = 4096
	requestTag = "## My request for Codex:"
)

// Options configures the adapter. Without a Sink nothing is hosted.
type Options struct {
	// Home is CODEX_HOME (default $CODEX_HOME, else ~/.codex).
	Home string
	Proc procscan.Scanner
	// Locks is the kernel's lock table (default /proc/locks).
	Locks string
	// ProcTTL caches the process and lock scans (default 1 s).
	ProcTTL time.Duration

	Bin             string // "codex"
	HostEnv         []string
	IdleTimeout     time.Duration
	ApprovalTimeout time.Duration
	DefaultCwd      string
	// Version is agentd's, sent as clientInfo.version.
	Version string
	// StartTimeout bounds the app-server handshake and thread start (default 30 s).
	StartTimeout time.Duration
	// KeyDelay is the pause between typed text and Enter in a Codex TUI (default 300 ms: the TUI takes
	// an Enter within 120 ms of fast typing as a newline, §11).
	KeyDelay time.Duration
	Sink     provider.Sink
	Broker   *approval.Broker
	Tmux     *inject.Tmux
	Log      *slog.Logger
}

// DefaultHome is $CODEX_HOME, else ~/.codex.
func DefaultHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// Available reports whether Codex is on this machine: its executable on PATH (hosting, driving) or its
// data directory (following). When neither is there the adapter is not registered at all.
func Available(bin, home string) bool {
	if _, err := exec.LookPath(cmp.Or(bin, "codex")); err == nil {
		return true
	}
	fi, err := os.Stat(cmp.Or(home, DefaultHome()))
	return err == nil && fi.IsDir()
}

type Adapter struct {
	opts Options

	mu        sync.Mutex
	metas     map[string]meta
	index     sessionIndex
	followers map[string]*follower
	scan      liveScan

	startMu   sync.Mutex
	hmu       sync.Mutex
	hosts     map[string]*hosted
	wasHosted map[string]bool
	// hostedUntil: the rollout size when its process ended with no follower (see follower).
	hostedUntil map[string]int64
}

func New(opts Options) *Adapter {
	opts.Home = cmp.Or(opts.Home, DefaultHome())
	if opts.Proc.Root == "" {
		opts.Proc = procscan.Default
	}
	opts.Locks = cmp.Or(opts.Locks, "/proc/locks")
	if opts.ProcTTL <= 0 {
		opts.ProcTTL = time.Second
	}
	opts.Bin = cmp.Or(opts.Bin, "codex")
	if opts.DefaultCwd == "" {
		opts.DefaultCwd, _ = os.UserHomeDir()
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 30 * time.Second
	}
	if opts.KeyDelay <= 0 {
		opts.KeyDelay = 300 * time.Millisecond
	}
	return &Adapter{opts: opts, metas: map[string]meta{}, followers: map[string]*follower{},
		hosts: map[string]*hosted{}, wasHosted: map[string]bool{}, hostedUntil: map[string]int64{}}
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) sessionsDir() string { return filepath.Join(a.opts.Home, "sessions") }

func (a *Adapter) log() *slog.Logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return slog.Default()
}

// record is one rollout line: {timestamp, ordinal?, type, payload} (§3.1).
type record struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// payload holds the payload fields agentd reads, for every record type: session_meta, turn_context,
// event_msg (Type is the event) and response_item (Type is the item).
type payload struct {
	Type string `json:"type"`

	// session_meta
	ID             string          `json:"id"`
	Cwd            string          `json:"cwd"`
	CliVersion     string          `json:"cli_version"`
	Source         json.RawMessage `json:"source"`
	HistoryMode    string          `json:"history_mode"`
	ParentThreadID string          `json:"parent_thread_id"`
	// turn_context
	Model string `json:"model"`

	// event_msg
	Message          string          `json:"message"` // user_message, agent_message, error
	Text             string          `json:"text"`    // agent_reasoning
	LastAgentMessage *string         `json:"last_agent_message"`
	Error            json.RawMessage `json:"error"`
	DurationMs       *int64          `json:"duration_ms"`
	Reason           string          `json:"reason"`
	Info             *tokenInfo      `json:"info"`
	Item             *turnItem       `json:"item"` // item_completed (paginated history)

	// response_item
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	CallID    string          `json:"call_id"`
	Output    json.RawMessage `json:"output"`
	Action    *struct {
		Type    string   `json:"type"`
		Command []string `json:"command"`
		Query   string   `json:"query"`
	} `json:"action"`
}

type usage struct {
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
}

type tokenInfo struct {
	Total *usage `json:"total_token_usage"`
	Last  *usage `json:"last_token_usage"`
}

// turnItem is a paginated item_completed item: PascalCase type, content [{type, text}] (§3.3).
type turnItem struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Content json.RawMessage `json:"content"`
}

func (i *turnItem) text() string { return contentText(i.Content) }

// contentText joins the text parts of a content array ([{type, text}], any case of type).
func contentText(raw json.RawMessage) string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var out []string
	for _, p := range parts {
		switch strings.ToLower(p.Type) {
		case "text", "input_text", "output_text":
			out = append(out, p.Text)
		case "image", "local_image", "input_image":
			out = append(out, "[Image]")
		}
	}
	return strings.Join(out, "\n")
}

// parseRecord decodes a line; ok is false for anything that is not a rollout record.
func parseRecord(line []byte) (record, payload, bool) {
	var r record
	if json.Unmarshal(line, &r) != nil || r.Type == "" {
		return r, payload{}, false
	}
	var p payload
	_ = json.Unmarshal(r.Payload, &p)
	return r, p, true
}

// promptText strips what an IDE puts before the user's words (§4: everything up to "## My request for
// Codex:").
func promptText(s string) string {
	if i := strings.Index(s, requestTag); i >= 0 {
		s = s[i+len(requestTag):]
	}
	return strings.TrimSpace(s)
}

// userText is the prompt of a user record of either history mode, ok false for other records.
func userText(p payload, paginated bool) (string, bool) {
	switch {
	case !paginated && p.Type == "user_message":
		return promptText(p.Message), true
	case paginated && p.Type == "item_completed" && p.Item != nil && p.Item.Type == "UserMessage":
		return promptText(p.Item.text()), true
	}
	return "", false
}

// agentText is the assistant text of an assistant record of either history mode.
func agentText(p payload, paginated bool) (string, bool) {
	switch {
	case !paginated && p.Type == "agent_message":
		return p.Message, true
	case paginated && p.Type == "item_completed" && p.Item != nil && p.Item.Type == "AgentMessage":
		return p.Item.text(), true
	}
	return "", false
}

type meta struct {
	size      int64
	mod       time.Time
	id, cwd   string
	preview   string
	model     string
	version   string
	hidden    bool // exec runs and sub-agent threads, as Codex's own default listing (§4)
	paginated bool
	inTurn    bool // the tail shows a turn started and not ended
}

type file struct {
	path string
	mod  time.Time
	size int64
}

// files lists the rollouts newest first. Compressed ones (.jsonl.zst) are skipped: the standard library
// has no zstd, and the compression feature is off by default (§3.5).
func (a *Adapter) files() []file {
	var out []file
	years, _ := os.ReadDir(a.sessionsDir())
	for _, y := range years {
		if !y.IsDir() {
			continue
		}
		months, _ := os.ReadDir(filepath.Join(a.sessionsDir(), y.Name()))
		for _, m := range months {
			if !m.IsDir() {
				continue
			}
			days, _ := os.ReadDir(filepath.Join(a.sessionsDir(), y.Name(), m.Name()))
			for _, d := range days {
				if !d.IsDir() {
					continue
				}
				dir := filepath.Join(a.sessionsDir(), y.Name(), m.Name(), d.Name())
				entries, _ := os.ReadDir(dir)
				for _, e := range entries {
					if e.IsDir() || !strings.HasPrefix(e.Name(), "rollout-") || !strings.HasSuffix(e.Name(), ".jsonl") {
						continue
					}
					if fi, err := e.Info(); err == nil {
						out = append(out, file{path: filepath.Join(dir, e.Name()), mod: fi.ModTime(), size: fi.Size()})
					}
				}
			}
		}
	}
	slices.SortFunc(out, func(x, y file) int { return y.mod.Compare(x.mod) })
	return out
}

// idFromName takes the thread id from "rollout-YYYY-MM-DDThh-mm-ss-<threadId>[_<rolloutId>].jsonl"
// (§2); the session_meta line is authoritative.
func idFromName(path string) string {
	base := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "rollout-"), ".jsonl")
	const ts = len("2006-01-02T15-04-05-")
	if len(base) <= ts {
		return base
	}
	id, _, _ := strings.Cut(base[ts:], "_")
	return id
}

func (a *Adapter) meta(f file) meta {
	a.mu.Lock()
	m, ok := a.metas[f.path]
	a.mu.Unlock()
	if ok && m.size == f.size && m.mod.Equal(f.mod) {
		return m
	}
	m = meta{size: f.size, mod: f.mod, id: idFromName(f.path)}
	head, _ := jsonl.ReadHead(f.path, headBytes)
	sawMeta := false
	for i, l := range head {
		r, p, ok := parseRecord(l)
		if !ok {
			continue
		}
		if r.Type == "session_meta" && !sawMeta { // later copies come from fork history
			sawMeta = true
			m.id, m.cwd, m.version = cmp.Or(p.ID, m.id), p.Cwd, p.CliVersion
			m.paginated = p.HistoryMode == "paginated"
			m.hidden = p.ParentThreadID != "" || hiddenSource(p.Source)
			continue
		}
		if r.Type == "event_msg" && m.preview == "" {
			if t, ok := userText(p, m.paginated); ok && t != "" {
				m.preview = t
			}
		}
		if sawMeta && m.preview != "" || i >= headLines {
			break
		}
	}
	tail := head
	if f.size > headBytes {
		tail, _ = jsonl.ReadTail(f.path, tailBytes)
	}
	for _, l := range tail {
		r, p, ok := parseRecord(l)
		if !ok {
			continue
		}
		switch {
		case r.Type == "turn_context" && p.Model != "":
			m.model = p.Model
		case r.Type == "event_msg" && (p.Type == "task_started" || p.Type == "turn_started"):
			m.inTurn = true
		case r.Type == "event_msg" && (p.Type == "task_complete" || p.Type == "turn_complete" || p.Type == "turn_aborted"):
			m.inTurn = false
		}
	}
	a.mu.Lock()
	a.metas[f.path] = m
	a.mu.Unlock()
	return m
}

// hiddenSource: Codex lists only interactive threads by default; agentd hides exec runs and sub-agents
// (an object source such as {"subagent":…}) and shows everything else, its own app-server threads
// included (their source value is not known, §13).
func hiddenSource(raw json.RawMessage) bool {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	if raw[0] == '{' {
		return true
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s == "exec"
}

// sessionIndex caches session_index.jsonl: {id, thread_name, updated_at} appended, the last entry of
// an id wins (§4).
type sessionIndex struct {
	size  int64
	mod   time.Time
	names map[string]string
}

func (a *Adapter) title(id, preview string) string {
	path := filepath.Join(a.opts.Home, "session_index.jsonl")
	fi, err := os.Stat(path)
	if err == nil {
		a.mu.Lock()
		if a.index.names == nil || a.index.size != fi.Size() || !a.index.mod.Equal(fi.ModTime()) {
			names := map[string]string{}
			lines, _ := jsonl.ReadTail(path, 8<<20)
			for _, l := range lines {
				var e struct {
					ID   string `json:"id"`
					Name string `json:"thread_name"`
				}
				if json.Unmarshal(l, &e) == nil && e.ID != "" && strings.TrimSpace(e.Name) != "" {
					names[e.ID] = e.Name
				}
			}
			a.index = sessionIndex{size: fi.Size(), mod: fi.ModTime(), names: names}
		}
		name := a.index.names[id]
		a.mu.Unlock()
		if name != "" {
			return name
		}
	}
	return event.Truncate(event.OneLine(preview), titleLen)
}

func (a *Adapter) session(f file, m meta, live map[string]owner) provider.Session {
	s := provider.Session{
		ID: m.id, Provider: Name, Title: a.title(m.id, m.preview), Cwd: m.cwd, Updated: f.mod, Path: f.path,
		Status: event.SessionIdle, Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone}, Experimental: true,
	}
	if h, ok := a.hostedSession(m.id); ok {
		s.Liveness, s.Status, s.PID = provider.Hosted, h.state(), h.pid()
		s.Drive = provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}
		return s
	}
	o, ok := live[m.id]
	if !ok {
		return s
	}
	s.Liveness = o.liveness
	if o.liveness != provider.Terminal {
		return s
	}
	if m.inTurn {
		s.Status = event.SessionBusy // approvals are not in the rollout: awaiting cannot be told (§3.4)
	}
	s.PID = o.tui
	if _, ok := a.pane(s); ok {
		s.Drive = provider.Drive{Prompt: provider.DriveTmux, CanAbort: true}
	}
	return s
}

func (a *Adapter) Discover(_ context.Context, opts provider.ListOptions) ([]provider.Session, error) {
	files := a.files()
	live := a.liveness()
	var out []provider.Session
	for _, f := range files {
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
		m := a.meta(f)
		if m.hidden && !a.IsHosted(m.id) {
			continue
		}
		if opts.Cwd != "" && filepath.Clean(m.cwd) != filepath.Clean(opts.Cwd) {
			continue
		}
		out = append(out, a.session(f, m, live))
	}
	for _, id := range a.hostedIDs() {
		if _, ok := a.find(id); ok {
			continue
		}
		if s, ok := a.hostedOnly(id); ok && (opts.Cwd == "" || filepath.Clean(s.Cwd) == filepath.Clean(opts.Cwd)) {
			out = append(out, s)
		}
	}
	slices.SortStableFunc(out, func(x, y provider.Session) int { return y.Updated.Compare(x.Updated) })
	return out, nil
}

// find looks a thread's rollout up by id: "*-<id>.jsonl" or "*-<id>_<rolloutId>.jsonl" in any day
// directory (archived threads are not listed, as in Codex).
func (a *Adapter) find(id string) (file, bool) {
	if !provider.ValidID(id) { // also keeps glob metacharacters out of the patterns below
		return file{}, false
	}
	var matches []string
	for _, pat := range []string{"rollout-*-" + id + ".jsonl", "rollout-*-" + id + "_*.jsonl"} {
		m, _ := filepath.Glob(filepath.Join(a.sessionsDir(), "*", "*", "*", pat))
		matches = append(matches, m...)
	}
	var best file
	for _, p := range matches {
		if idFromName(p) != id {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(best.mod) {
			best = file{path: p, mod: fi.ModTime(), size: fi.Size()}
		}
	}
	return best, best.path != ""
}

func (a *Adapter) Lookup(_ context.Context, id string) (provider.Session, bool, error) {
	f, ok := a.find(id)
	if !ok {
		s, ok := a.hostedOnly(id)
		return s, ok, nil
	}
	return a.session(f, a.meta(f), a.liveness()), true, nil
}

func (a *Adapter) History(_ context.Context, id string, limit int) ([]provider.HistoryEntry, error) {
	out := []provider.HistoryEntry{}
	f, ok := a.find(id)
	if !ok {
		return out, nil
	}
	paginated := a.meta(f).paginated
	for window := int64(256 << 10); ; window *= 4 {
		lines, err := jsonl.ReadTail(f.path, window)
		if err != nil {
			return nil, err
		}
		out = historyEntries(lines, paginated)
		if limit > 0 && len(out) >= limit || window >= f.size {
			break
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func historyEntries(lines [][]byte, paginated bool) []provider.HistoryEntry {
	out := []provider.HistoryEntry{}
	for _, l := range lines {
		r, p, ok := parseRecord(l)
		if !ok || r.Type != "event_msg" {
			continue
		}
		if t, ok := userText(p, paginated); ok && t != "" {
			out = append(out, provider.HistoryEntry{Role: "user", Text: t})
		} else if t, ok := agentText(p, paginated); ok && strings.TrimSpace(t) != "" {
			out = append(out, provider.HistoryEntry{Role: "assistant", Text: t})
		}
	}
	return out
}

func (a *Adapter) Raw(_ context.Context, id string, limit int) ([]any, error) {
	f, ok := a.find(id)
	if !ok {
		return nil, provider.ErrNotFound
	}
	lines, err := jsonl.ReadTail(f.path, 8<<20)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	out := make([]any, 0, len(lines))
	for _, l := range lines {
		out = append(out, json.RawMessage(l))
	}
	return out, nil
}

// Info reports the model and Codex version last used, from the newest rollout (no account: agentd
// never reads auth.json, §12).
func (a *Adapter) Info(_ context.Context) provider.Info {
	info := provider.Info{Experimental: true}
	for _, f := range a.files() {
		m := a.meta(f)
		info.Model, info.Version = cmp.Or(info.Model, m.model), cmp.Or(info.Version, m.version)
		if info.Model != "" && info.Version != "" {
			break
		}
	}
	return info
}

func (a *Adapter) Follow(_ context.Context, id string) (provider.Follower, error) {
	if _, ok := a.find(id); !ok && !a.IsHosted(id) {
		return nil, provider.ErrNotFound
	}
	f := &follower{a: a, id: id}
	a.hmu.Lock()
	f.skipBacklog = a.wasHosted[id]
	f.skipUntil = a.hostedUntil[id]
	a.hmu.Unlock()
	a.mu.Lock()
	a.followers[id] = f
	a.mu.Unlock()
	return f, nil
}

// hostedOnly describes a hosted session whose rollout is not found yet.
func (a *Adapter) hostedOnly(id string) (provider.Session, bool) {
	h, ok := a.hostedSession(id)
	if !ok {
		return provider.Session{}, false
	}
	return provider.Session{ID: id, Provider: Name, Cwd: h.cwd, Updated: h.started, Status: h.state(), Liveness: provider.Hosted,
		PID: h.pid(), Experimental: true,
		Drive: provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}}, true
}

func (a *Adapter) pane(s provider.Session) (inject.Pane, bool) {
	if a.opts.Tmux == nil || s.PID <= 0 {
		return inject.Pane{}, false
	}
	return a.opts.Tmux.PaneFor(s.PID)
}
