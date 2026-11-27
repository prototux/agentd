// Package pi follows pi coding-agent sessions (~/.pi/agent/sessions/--<cwd>--/<ts>_<id>.jsonl, format
// per pi's docs/session-format.md, version 3): discovery, liveness from /proc, and parsing into the
// message vocabulary; hosted sessions run as "pi --mode rpc" (host.go).
package pi

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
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
const Name = "pi"

const (
	headBytes = 64 << 10
	tailBytes = 256 << 10
	titleLen  = 64
)

type Options struct {
	Dir  string // ~/.pi/agent (PI_CODING_AGENT_DIR)
	Proc procscan.Scanner
	// ProcTTL caches the process scan (default 1 s).
	ProcTTL time.Duration

	// Driving. Without a Sink nothing is hosted.
	Bin         string // "pi"
	HostEnv     []string
	IdleTimeout time.Duration
	// ApprovalTimeout denies (confirm false) or cancels a dialog the phone leaves unanswered this long
	// (0: never).
	ApprovalTimeout time.Duration
	DefaultCwd      string
	// Extension is where the approval extension is written and loaded from (-e) for every hosted pi;
	// empty: none (tests with the fake pi).
	Extension string
	// ExtensionWait is how long a new hosted pi has to report the extension loaded before agentd ends
	// it (0: 15s).
	ExtensionWait time.Duration
	Sink          provider.Sink
	Broker        *approval.Broker
	Tmux          *inject.Tmux
	Term          *inject.Term // pty relays ("agentd pi" outside tmux)
	Log           *slog.Logger
}

type Adapter struct {
	opts Options

	mu        sync.Mutex
	metas     map[string]meta
	procAt    time.Time
	procs     []procscan.Proc
	version   string
	followers map[string]*follower

	startMu   sync.Mutex
	hmu       sync.Mutex
	hosts     map[string]*hostedPi
	wasHosted map[string]bool
	// hostedUntil: the session file size when its process ended with no follower (see follower).
	hostedUntil map[string]int64
}

func New(opts Options) *Adapter {
	if opts.Dir == "" {
		if d := os.Getenv("PI_CODING_AGENT_DIR"); d != "" {
			opts.Dir = d
		} else {
			home, _ := os.UserHomeDir()
			opts.Dir = filepath.Join(home, ".pi", "agent")
		}
	}
	if opts.Proc.Root == "" {
		opts.Proc = procscan.Default
	}
	if opts.ProcTTL <= 0 {
		opts.ProcTTL = time.Second
	}
	if opts.Bin == "" {
		opts.Bin = "pi"
	}
	if opts.DefaultCwd == "" {
		opts.DefaultCwd, _ = os.UserHomeDir()
	}
	return &Adapter{opts: opts, metas: map[string]meta{}, followers: map[string]*follower{},
		hosts: map[string]*hostedPi{}, wasHosted: map[string]bool{}, hostedUntil: map[string]int64{}}
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) sessionsDir() string { return filepath.Join(a.opts.Dir, "sessions") }

// entry is the part of a session line agentd reads.
type entry struct {
	Type      string   `json:"type"`
	ID        string   `json:"id"`
	Timestamp string   `json:"timestamp"`
	Cwd       string   `json:"cwd"`
	Name      string   `json:"name"`    // session_info
	Summary   string   `json:"summary"` // compaction
	ModelID   string   `json:"modelId"` // model_change
	Message   *message `json:"message"`
}

type message struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Model        string          `json:"model"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	ToolCallID   string          `json:"toolCallId"`
	ToolName     string          `json:"toolName"`
	IsError      bool            `json:"isError"`
	Usage        *struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
		Cost       struct {
			Total float64 `json:"total"`
		} `json:"cost"`
	} `json:"usage"`
}

type block struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

func (m *message) blocks() []block {
	if m == nil || len(m.Content) == 0 {
		return nil
	}
	if m.Content[0] == '"' {
		var s string
		_ = json.Unmarshal(m.Content, &s)
		return []block{{Type: "text", Text: s}}
	}
	var bs []block
	_ = json.Unmarshal(m.Content, &bs)
	return bs
}

func (m *message) text() string {
	var parts []string
	for _, b := range m.blocks() {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n")
}

type meta struct {
	size     int64
	mod      time.Time
	id, cwd  string
	title    string
	model    string
	lastRole string // role of the last message entry, for the live status
	lastStop string
}

type file struct {
	path string
	mod  time.Time
	size int64
}

func (a *Adapter) files() []file {
	dirs, err := os.ReadDir(a.sessionsDir())
	if err != nil {
		return nil
	}
	var out []file
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(a.sessionsDir(), d.Name())
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			if fi, err := e.Info(); err == nil {
				out = append(out, file{path: filepath.Join(dir, e.Name()), mod: fi.ModTime(), size: fi.Size()})
			}
		}
	}
	slices.SortFunc(out, func(x, y file) int { return y.mod.Compare(x.mod) })
	return out
}

// idFromName takes the id from "<timestamp>_<id>.jsonl"; the header line is authoritative.
func idFromName(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if i := strings.LastIndexByte(base, '_'); i >= 0 {
		return base[i+1:]
	}
	return base
}

func (a *Adapter) meta(f file) meta {
	a.mu.Lock()
	m, ok := a.metas[f.path]
	a.mu.Unlock()
	if ok && m.size == f.size && m.mod.Equal(f.mod) {
		return m
	}
	m = meta{size: f.size, mod: f.mod, id: idFromName(f.path)}
	var firstPrompt, name string
	scan := func(lines [][]byte, last bool) {
		for _, l := range lines {
			var e entry
			if json.Unmarshal(l, &e) != nil {
				continue
			}
			switch e.Type {
			case "session":
				m.id, m.cwd = firstNonEmpty(e.ID, m.id), e.Cwd
			case "session_info":
				if e.Name != "" {
					name = e.Name
				}
			case "message":
				if e.Message == nil || e.Message.Role == "system" {
					continue
				}
				if firstPrompt == "" && e.Message.Role == "user" {
					firstPrompt = e.Message.text()
				}
				if last {
					m.lastRole, m.lastStop = e.Message.Role, e.Message.StopReason
					if e.Message.Model != "" {
						m.model = e.Message.Model
					}
				}
			}
		}
	}
	head, _ := jsonl.ReadHead(f.path, headBytes)
	scan(head, f.size <= headBytes)
	if f.size > headBytes {
		tail, _ := jsonl.ReadTail(f.path, tailBytes)
		scan(tail, true)
	}
	m.title = firstNonEmpty(name, event.Truncate(event.OneLine(firstPrompt), titleLen))
	a.mu.Lock()
	a.metas[f.path] = m
	a.mu.Unlock()
	return m
}

// running lists live pi processes (cached briefly).
func (a *Adapter) running() []procscan.Proc {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.procs == nil || time.Since(a.procAt) > a.opts.ProcTTL {
		a.procs = a.opts.Proc.Find(func(args []string) bool {
			return procscan.Program(args) == "pi" && !slices.Contains(args, "--version") && !slices.Contains(args, "--help")
		})
		a.procAt = time.Now()
	}
	return a.procs
}

// liveByID maps session ids to the pi process that has them open: by --session/--session-id (as a
// pty relay started it: pi rewrites its own command line to "pi"), else by cwd to the sessions of that
// directory written since the process started (procscan.Attribute; pi has no registry).
func (a *Adapter) liveByID(files []file) map[string]procscan.Match {
	out := map[string]procscan.Match{}
	byCwd := map[string][]procscan.Proc{}
	hosted := a.hostedPIDs()
	claimed := map[int]bool{}
	for _, p := range a.relayed() {
		if hosted[p.PID] {
			continue
		}
		if want := idFromName(procscan.Flag(p.Args, "--session", "--session-id")); want != "" {
			for _, f := range files {
				if id := idFromName(f.path); strings.HasPrefix(id, want) {
					out[id] = procscan.Match{Proc: p, Exact: true}
					claimed[p.PID] = true
					break
				}
			}
		}
	}
	for _, p := range a.running() {
		if hosted[p.PID] || claimed[p.PID] {
			continue
		}
		if s := procscan.Flag(p.Args, "--session", "--session-id"); s != "" {
			out[idFromName(s)] = procscan.Match{Proc: p, Exact: true}
			continue
		}
		if p.Cwd != "" {
			byCwd[filepath.Clean(p.Cwd)] = append(byCwd[filepath.Clean(p.Cwd)], p)
		}
	}
	if len(byCwd) == 0 {
		return out
	}
	cands := map[string][]procscan.Candidate{}
	for _, f := range files {
		m := a.meta(f)
		if m.cwd == "" || byCwd[filepath.Clean(m.cwd)] == nil {
			continue
		}
		if _, claimed := out[m.id]; claimed || a.IsHosted(m.id) {
			continue
		}
		cands[filepath.Clean(m.cwd)] = append(cands[filepath.Clean(m.cwd)], procscan.Candidate{ID: m.id, Mod: f.mod})
	}
	for cwd, procs := range byCwd {
		for id, m := range a.opts.Proc.Attribute(procs, cands[cwd]) {
			out[id] = m
		}
	}
	return out
}

func (a *Adapter) session(f file, m meta, live map[string]procscan.Match) provider.Session {
	s := provider.Session{
		ID: m.id, Provider: Name, Title: m.title, Cwd: m.cwd, Updated: f.mod, Path: f.path,
		Status: event.SessionIdle, Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone},
	}
	if h, ok := a.hostedSession(m.id); ok && !a.takenOver(m.id, h) {
		s.Liveness, s.Status, s.PID = provider.Hosted, h.state(), h.cmd.Process.Pid
		s.Drive = provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}
		return s
	}
	if p, ok := live[m.id]; ok {
		s.Liveness = provider.Terminal
		if p.Exact { // else the process may hold another session: nothing goes to its pane
			s.PID = p.PID
		}
		if _, ok := a.pane(s); ok {
			s.Drive = provider.Drive{Prompt: provider.DriveTmux, CanAbort: true}
		} else if _, ok := a.relay(s); ok {
			s.Drive = provider.Drive{Prompt: provider.DrivePTY, CanAbort: true}
		}
		// pi writes a message when it completes: a trailing prompt, tool result or tool call means a
		// turn is running.
		if m.lastRole == "user" || m.lastRole == "toolResult" || (m.lastRole == "assistant" && m.lastStop == "toolUse") {
			s.Status = event.SessionBusy
		}
	}
	return s
}

func (a *Adapter) Discover(_ context.Context, opts provider.ListOptions) ([]provider.Session, error) {
	files := a.files()
	live := a.liveByID(files)
	var out []provider.Session
	for _, f := range files {
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
		m := a.meta(f)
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

func (a *Adapter) find(id string) (file, bool) {
	if !provider.ValidID(id) { // also keeps glob metacharacters out of the pattern below
		return file{}, false
	}
	matches, _ := filepath.Glob(filepath.Join(a.sessionsDir(), "*", "*_"+id+".jsonl"))
	for _, p := range matches {
		if fi, err := os.Stat(p); err == nil {
			return file{path: p, mod: fi.ModTime(), size: fi.Size()}, true
		}
	}
	return file{}, false
}

func (a *Adapter) Lookup(_ context.Context, id string) (provider.Session, bool, error) {
	f, ok := a.find(id)
	if !ok {
		s, ok := a.hostedOnly(id)
		return s, ok, nil
	}
	return a.session(f, a.meta(f), a.liveByID(a.files())), true, nil
}

func (a *Adapter) History(_ context.Context, id string, limit int) ([]provider.HistoryEntry, error) {
	out := []provider.HistoryEntry{}
	f, ok := a.find(id)
	if !ok {
		return out, nil
	}
	// From the end, a growing window, until it holds limit entries (session files grow large).
	for window := int64(256 << 10); ; window *= 4 {
		lines, err := jsonl.ReadTail(f.path, window)
		if err != nil {
			return nil, err
		}
		out = historyEntries(lines)
		if limit > 0 && len(out) >= limit || window >= f.size {
			break
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func historyEntries(lines [][]byte) []provider.HistoryEntry {
	out := []provider.HistoryEntry{}
	for _, l := range lines {
		var e entry
		if json.Unmarshal(l, &e) != nil || e.Type != "message" || e.Message == nil {
			continue
		}
		switch e.Message.Role {
		case "user":
			if t := e.Message.text(); t != "" {
				out = append(out, provider.HistoryEntry{Role: "user", Text: t})
			}
		case "assistant":
			for _, b := range e.Message.blocks() {
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					out = append(out, provider.HistoryEntry{Role: "assistant", Text: b.Text})
				}
			}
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

func (a *Adapter) Info(_ context.Context) provider.Info {
	info := provider.Info{Version: a.piVersion()}
	if files := a.files(); len(files) > 0 {
		info.Model = a.meta(files[0]).model
	}
	return info
}

// piVersion reads the version of the installed pi package next to the pi executable, if found.
func (a *Adapter) piVersion() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.version != "" {
		return a.version
	}
	a.version = "Unknown"
	exe, err := lookPath("pi")
	if err != nil {
		return a.version
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	// /usr/lib/node_modules/pi/packages/coding-agent/dist/bundle/cli.js -> packages/coding-agent/package.json
	for dir := filepath.Dir(exe); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		b, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err != nil {
			continue
		}
		var pkg struct{ Version string }
		if json.Unmarshal(b, &pkg) == nil && pkg.Version != "" {
			a.version = pkg.Version
		}
		break
	}
	return a.version
}

func (a *Adapter) Follow(_ context.Context, id string) (provider.Follower, error) {
	if _, ok := a.find(id); !ok && !a.IsHosted(id) {
		return nil, provider.ErrNotFound
	}
	f := &follower{a: a, id: id, parser: NewParser(id)}
	a.hmu.Lock()
	f.skipBacklog = a.wasHosted[id]
	f.skipUntil = a.hostedUntil[id]
	a.hmu.Unlock()
	a.mu.Lock()
	a.followers[id] = f
	a.mu.Unlock()
	return f, nil
}

// hostedOnly describes a hosted session whose file does not exist yet.
func (a *Adapter) hostedOnly(id string) (provider.Session, bool) {
	h, ok := a.hostedSession(id)
	if !ok {
		return provider.Session{}, false
	}
	return provider.Session{ID: id, Provider: Name, Cwd: h.cwd, Updated: h.started, Status: h.state(), Liveness: provider.Hosted,
		PID: h.cmd.Process.Pid, Drive: provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}}, true
}

func (a *Adapter) pane(s provider.Session) (inject.Pane, bool) {
	if a.opts.Tmux == nil || s.PID <= 0 {
		return inject.Pane{}, false
	}
	return a.opts.Tmux.PaneFor(s.PID)
}

// relayed lists the pi processes that run under a pty relay, with the arguments the relay gave them.
func (a *Adapter) relayed() []procscan.Proc {
	if a.opts.Term == nil {
		return nil
	}
	var out []procscan.Proc
	for _, r := range a.opts.Term.Relays() {
		if procscan.Program(r.Args) == "pi" {
			out = append(out, procscan.Proc{PID: r.PID, Args: r.Args})
		}
	}
	return out
}

func (a *Adapter) relay(s provider.Session) (inject.Relay, bool) {
	if a.opts.Term == nil || s.PID <= 0 {
		return inject.Relay{}, false
	}
	return a.opts.Term.RelayFor(s.PID)
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
