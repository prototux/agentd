// Package claude follows and drives Claude Code sessions: transcript discovery under
// ~/.claude/projects, liveness from the session registry (~/.claude/sessions) with a /proc fallback,
// transcript parsing into the message vocabulary, hosted headless processes (host.go) and delivery into
// terminal sessions (drive.go).
package claude

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
const Name = "claude"

const (
	headBytes = 64 << 10  // read for cwd and the first prompt
	tailBytes = 256 << 10 // read for the AI title, model and version
	titleLen  = 64        // first-prompt titles are cut like even-terminal's
	// recentWrite is how fresh a transcript must be for a fallback-detected session to count as busy.
	recentWrite = 30 * time.Second
)

// Options locate Claude Code's files; zero values use the real home directory.
type Options struct {
	Home       string // ~/.claude
	ConfigFile string // ~/.claude.json (account details for /info)
	Proc       procscan.Scanner
	// RegistryTTL caches the session registry (default 500 ms).
	RegistryTTL time.Duration

	// Driving. Without a Sink nothing is hosted (follow-only, as in tests of the parser).
	Bin         string        // claude executable ("claude")
	HostEnv     []string      // extra environment for hosted processes (tests)
	IdleTimeout time.Duration // end a hosted process idle this long; 0 never
	// ApprovalTimeout denies a permission request or question the phone leaves unanswered this long
	// (0: never).
	ApprovalTimeout time.Duration
	DefaultCwd      string // new sessions without a cwd (even-terminal's config cwd; else home)
	Sink            provider.Sink
	Broker          *approval.Broker
	Hooks           HookState // the hook receiver
	Stop            *inject.StopQueue
	Tmux            *inject.Tmux
	Term            *inject.Term // pty relays ("agentd claude" outside tmux)
	Log             *slog.Logger
}

// HookState is what the hook receiver knows about terminal sessions.
type HookState interface {
	// Hooked: the session calls the global hooks (its permission requests reach the phone).
	Hooked(id string) bool
	// DialogOpen: the session may show a permission dialog in its terminal.
	DialogOpen(id string) bool
}

type Adapter struct {
	opts Options
	reg  *registry

	mu        sync.Mutex
	metas     map[string]meta // by transcript path
	paths     map[string]string
	procAt    time.Time
	procs     []procscan.Proc
	followers map[string]*follower

	startMu sync.Mutex // one session start at a time (two prompts must not start two processes)
	hmu     sync.Mutex
	hosts   map[string]*hosted // by session id
	// wasHosted: sessions hosted in this run; the hub has their content from the process output.
	wasHosted map[string]bool
	// hostedUntil: for a session whose process ended while no follower existed, the transcript size
	// then; a later follower skips up to there only and publishes what a terminal wrote after.
	hostedUntil map[string]int64
}

func New(opts Options) *Adapter {
	home, _ := os.UserHomeDir()
	if opts.Home == "" {
		opts.Home = filepath.Join(home, ".claude")
	}
	if opts.ConfigFile == "" {
		opts.ConfigFile = filepath.Join(filepath.Dir(opts.Home), ".claude.json")
	}
	if opts.Proc.Root == "" {
		opts.Proc = procscan.Default
	}
	if opts.RegistryTTL <= 0 {
		opts.RegistryTTL = 500 * time.Millisecond
	}
	if opts.Bin == "" {
		opts.Bin = "claude"
	}
	if opts.DefaultCwd == "" {
		opts.DefaultCwd = home
	}
	return &Adapter{
		opts:        opts,
		reg:         &registry{dir: filepath.Join(opts.Home, "sessions"), proc: opts.Proc, ttl: opts.RegistryTTL},
		metas:       map[string]meta{},
		paths:       map[string]string{},
		followers:   map[string]*follower{},
		hosts:       map[string]*hosted{},
		wasHosted:   map[string]bool{},
		hostedUntil: map[string]int64{},
	}
}

func (a *Adapter) log() *slog.Logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return slog.Default()
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) projects() string { return filepath.Join(a.opts.Home, "projects") }

// ProjectDir is the directory name Claude Code uses for a cwd: every non-alphanumeric character
// becomes '-' (/tmp/x.y -> -tmp-x-y).
func ProjectDir(cwd string) string {
	b := []byte(cwd)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

// meta is what a listing needs from a transcript, cached by path, size and modification time.
type meta struct {
	size    int64
	mod     time.Time
	cwd     string
	title   string
	model   string
	version string
}

type file struct {
	id, path string
	mod      time.Time
	size     int64
}

// files lists the top-level transcripts (subagent transcripts live in <id>/subagents/ and are skipped).
func (a *Adapter) files() []file {
	dirs, err := os.ReadDir(a.projects())
	if err != nil {
		return nil
	}
	var out []file
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(a.projects(), d.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, file{id: strings.TrimSuffix(name, ".jsonl"), path: filepath.Join(dir, name), mod: fi.ModTime(), size: fi.Size()})
		}
	}
	return out
}

func (a *Adapter) meta(f file) meta {
	a.mu.Lock()
	m, ok := a.metas[f.path]
	a.mu.Unlock()
	if ok && m.size == f.size && m.mod.Equal(f.mod) {
		return m
	}
	m = meta{size: f.size, mod: f.mod}
	var firstPrompt, aiTitle string
	head, _ := jsonl.ReadHead(f.path, headBytes)
	scan := func(lines [][]byte, fromTail bool) {
		for _, line := range lines {
			var r record
			if json.Unmarshal(line, &r) != nil || r.IsSidechain {
				continue
			}
			if m.cwd == "" && r.Cwd != "" {
				m.cwd = r.Cwd
			}
			if r.Version != "" && fromTail {
				m.version = r.Version
			}
			switch r.Type {
			case "ai-title":
				if r.AITitle != "" {
					aiTitle = r.AITitle
				}
			case "user":
				if firstPrompt == "" && !r.IsMeta && !r.IsCompactSummary {
					if s, ok := r.Message.text(); ok && !strings.HasPrefix(s, "<") {
						firstPrompt = s
					}
				}
			case "assistant":
				if fromTail && r.Message != nil && r.Message.Model != "" && r.Message.Model != "<synthetic>" {
					m.model = r.Message.Model
				}
			}
		}
	}
	scan(head, false)
	if f.size > headBytes {
		tail, _ := jsonl.ReadTail(f.path, tailBytes)
		scan(tail, true)
	} else {
		scan(head, true)
	}
	m.title = aiTitle
	if m.title == "" {
		m.title = event.Truncate(event.OneLine(firstPrompt), titleLen)
	}
	a.mu.Lock()
	a.metas[f.path] = m
	a.mu.Unlock()
	return m
}

// live fills liveness, status, drive and pid for a session.
func (a *Adapter) live(s *provider.Session, f *file, byCwd map[string]procscan.Match) {
	s.Drive = provider.Drive{Prompt: provider.DriveNone}
	hostPID := 0
	if h, ok := a.hostedSession(s.ID); ok {
		if !a.takenOver(s.ID, h) {
			s.Liveness, s.Status, s.PID = provider.Hosted, h.status(), h.pid()
			s.Drive = provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}
			return
		}
		hostPID = h.pid() // ending: the terminal that resumed the session is the one to describe
	}
	var reg *RegEntry
	e, ok := a.reg.get(s.ID)
	if ok && hostPID != 0 && e.PID == hostPID {
		e, ok = a.reg.other(s.ID, hostPID)
	}
	if ok {
		s.Liveness, s.Status, s.PID = provider.Terminal, e.State(), e.PID
		reg = &e
	} else {
		s.Liveness, s.Status = provider.Ended, event.SessionIdle
		if m, ok := byCwd[s.ID]; ok {
			s.Liveness = provider.Terminal
			if m.Exact { // else the process may hold another conversation: nothing goes to its pane
				s.PID = m.PID
			}
			if f != nil && time.Since(f.mod) < recentWrite {
				s.Status = event.SessionBusy
			}
		}
	}
	if s.Liveness == provider.Terminal {
		s.Drive = a.terminalDrive(*s, reg)
	}
}

// unregistered maps session ids to live claude processes that the registry does not list (older
// Claude Code versions, or a registry write that failed): by --resume/--session-id, else by cwd to the
// sessions of that project directory written since the process started (procscan.Attribute). files
// must hold every transcript of those directories; nil lists them.
func (a *Adapter) unregistered(files []file) map[string]procscan.Match {
	entries, pids := a.reg.load()
	out := map[string]procscan.Match{}
	byDir := map[string][]procscan.Proc{}
	hosted := a.hostedPIDs()
	for _, p := range a.running() {
		if pids[p.PID] || hosted[p.PID] || slices.Contains(p.Args, "--version") {
			continue
		}
		if id := procscan.Flag(p.Args, "--resume", "-r", "--session-id"); id != "" && !slices.Contains(p.Args, "--fork-session") {
			out[id] = procscan.Match{Proc: p, Exact: true}
			continue
		}
		if p.Cwd != "" {
			dir := filepath.Join(a.projects(), ProjectDir(p.Cwd))
			byDir[dir] = append(byDir[dir], p)
		}
	}
	for dir, procs := range byDir {
		var cands []procscan.Candidate
		for _, f := range a.filesIn(dir, files) {
			if _, claimed := out[f.id]; claimed {
				continue
			}
			if _, registered := entries[f.id]; registered || a.IsHosted(f.id) {
				continue
			}
			cands = append(cands, procscan.Candidate{ID: f.id, Mod: f.mod})
		}
		for id, m := range a.opts.Proc.Attribute(procs, cands) {
			out[id] = m
		}
	}
	return out
}

// filesIn returns the transcripts of one project directory: from files, or read from disk when nil.
func (a *Adapter) filesIn(dir string, files []file) []file {
	var out []file
	if files != nil {
		for _, f := range files {
			if filepath.Dir(f.path) == dir {
				out = append(out, f)
			}
		}
		return out
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, file{id: strings.TrimSuffix(e.Name(), ".jsonl"), path: filepath.Join(dir, e.Name()), mod: fi.ModTime(), size: fi.Size()})
		}
	}
	return out
}

// running lists claude processes, cached as long as the registry.
func (a *Adapter) running() []procscan.Proc {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.procs == nil || time.Since(a.procAt) > a.opts.RegistryTTL {
		a.procs = a.opts.Proc.Find(func(args []string) bool { return procscan.Program(args) == "claude" })
		a.procAt = time.Now()
	}
	return a.procs
}

func (a *Adapter) session(f file, m meta) provider.Session {
	return provider.Session{ID: f.id, Provider: Name, Title: m.title, Cwd: m.cwd, Updated: f.mod, Path: f.path}
}

func (a *Adapter) Discover(_ context.Context, opts provider.ListOptions) ([]provider.Session, error) {
	files := a.files()
	slices.SortFunc(files, func(x, y file) int { return y.mod.Compare(x.mod) })
	entries, _ := a.reg.load()
	byCwd := a.unregistered(files)
	seen := map[string]bool{}
	var out []provider.Session
	for _, f := range files {
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
		if opts.Cwd != "" && filepath.Base(filepath.Dir(f.path)) != ProjectDir(opts.Cwd) {
			continue
		}
		m := a.meta(f)
		if opts.Cwd != "" && m.cwd != "" && filepath.Clean(m.cwd) != filepath.Clean(opts.Cwd) {
			continue
		}
		s := a.session(f, m)
		a.live(&s, &f, byCwd)
		seen[s.ID] = true
		out = append(out, s)
	}
	// Hosted sessions whose transcript does not exist yet.
	for _, id := range a.hostedIDs() {
		if seen[id] {
			continue
		}
		if _, ok := a.path(id); ok {
			continue
		}
		if s, ok := a.hostedOnly(id); ok && (opts.Cwd == "" || filepath.Clean(s.Cwd) == filepath.Clean(opts.Cwd)) {
			seen[id] = true
			out = append(out, s)
		}
	}
	// Live sessions without a transcript yet (started, nothing typed).
	for id, e := range entries {
		if seen[id] || (opts.Cwd != "" && filepath.Clean(e.Cwd) != filepath.Clean(opts.Cwd)) {
			continue
		}
		if _, ok := a.path(id); ok {
			continue // older than the listing limit
		}
		s := provider.Session{ID: id, Provider: Name, Cwd: e.Cwd, Title: e.Name, Updated: time.UnixMilli(e.UpdatedAt)}
		a.live(&s, nil, nil)
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(x, y provider.Session) int { return y.Updated.Compare(x.Updated) })
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out, nil
}

// path finds the transcript of a session id.
func (a *Adapter) path(id string) (string, bool) {
	if !provider.ValidID(id) { // also keeps glob metacharacters out of the pattern below
		return "", false
	}
	a.mu.Lock()
	p, ok := a.paths[id]
	a.mu.Unlock()
	if ok {
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	var candidates []string
	if e, ok := a.reg.get(id); ok {
		candidates = append(candidates, filepath.Join(a.projects(), ProjectDir(e.Cwd), id+".jsonl"))
	}
	glob, _ := filepath.Glob(filepath.Join(a.projects(), "*", id+".jsonl"))
	candidates = append(candidates, glob...)
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			a.mu.Lock()
			a.paths[id] = c
			a.mu.Unlock()
			return c, true
		}
	}
	return "", false
}

func (a *Adapter) Lookup(_ context.Context, id string) (provider.Session, bool, error) {
	p, ok := a.path(id)
	if !ok {
		if s, ok := a.hostedOnly(id); ok {
			return s, true, nil
		}
		e, live := a.reg.get(id)
		if !live {
			return provider.Session{}, false, nil
		}
		s := provider.Session{ID: id, Provider: Name, Cwd: e.Cwd, Title: e.Name, Updated: time.UnixMilli(e.UpdatedAt)}
		a.live(&s, nil, nil)
		return s, true, nil
	}
	fi, err := os.Stat(p)
	if err != nil {
		return provider.Session{}, false, nil
	}
	f := file{id: id, path: p, mod: fi.ModTime(), size: fi.Size()}
	s := a.session(f, a.meta(f))
	var byCwd map[string]procscan.Match
	if _, ok := a.reg.get(id); !ok {
		byCwd = a.unregistered(nil) // every transcript of the directory, so Lookup agrees with Discover
	}
	a.live(&s, &f, byCwd)
	return s, true, nil
}

func (a *Adapter) History(_ context.Context, id string, limit int) ([]provider.HistoryEntry, error) {
	p, ok := a.path(id)
	if !ok {
		return []provider.HistoryEntry{}, nil
	}
	// Read from the end, a growing window, until it holds limit entries: transcripts reach tens of MB
	// and /history wants the last few turns.
	var out []provider.HistoryEntry
	for window := int64(historyWindow); ; window *= 4 {
		lines, err := jsonl.ReadTail(p, window)
		if err != nil {
			return nil, err
		}
		out = historyEntries(lines)
		fi, err := os.Stat(p)
		if limit > 0 && len(out) >= limit || err != nil || window >= fi.Size() {
			break
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// historyWindow is the first tail read by History.
const historyWindow = 256 << 10

func historyEntries(lines [][]byte) []provider.HistoryEntry {
	out := []provider.HistoryEntry{}
	for _, line := range lines {
		var r record
		if json.Unmarshal(line, &r) != nil || r.IsSidechain || r.IsMeta || r.IsCompactSummary || r.Message == nil {
			continue
		}
		switch r.Type {
		case "user":
			s, ok := r.Message.text()
			if !ok {
				for _, b := range r.Message.blocks() {
					if b.Type == "text" && !strings.HasPrefix(b.Text, interruptedText) {
						s = strings.TrimSpace(s + "\n" + b.Text)
					}
				}
			} else if strings.HasPrefix(s, "<") || strings.HasPrefix(s, interruptedText) {
				s = ""
			}
			if s != "" {
				out = append(out, provider.HistoryEntry{Role: "user", Text: s})
			}
		case "assistant":
			if r.IsAPIError {
				continue
			}
			for _, b := range r.Message.blocks() {
				if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
					out = append(out, provider.HistoryEntry{Role: "assistant", Text: b.Text})
				}
			}
		}
	}
	return out
}

func (a *Adapter) Raw(_ context.Context, id string, limit int) ([]any, error) {
	p, ok := a.path(id)
	if !ok {
		return nil, provider.ErrNotFound
	}
	lines, err := jsonl.ReadTail(p, 8<<20)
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
	var info provider.Info
	if b, err := os.ReadFile(a.opts.ConfigFile); err == nil {
		var cfg struct {
			OAuthAccount struct {
				EmailAddress     string `json:"emailAddress"`
				OrganizationName string `json:"organizationName"`
				OrganizationType string `json:"organizationType"`
			} `json:"oauthAccount"`
		}
		if json.Unmarshal(b, &cfg) == nil {
			info.Email = cfg.OAuthAccount.EmailAddress
			info.Organization = cfg.OAuthAccount.OrganizationName
			info.SubscriptionType = strings.TrimPrefix(cfg.OAuthAccount.OrganizationType, "claude_")
		}
	}
	// Model and version as last used: from the newest transcripts.
	files := a.files()
	slices.SortFunc(files, func(x, y file) int { return y.mod.Compare(x.mod) })
	for _, f := range files[:min(len(files), 5)] {
		m := a.meta(f)
		info.Model = firstNonEmpty(info.Model, m.model)
		info.Version = firstNonEmpty(info.Version, m.version)
		if info.Model != "" && info.Version != "" {
			break
		}
	}
	return info
}

func (a *Adapter) Follow(_ context.Context, id string) (provider.Follower, error) {
	f := newFollower(a, id)
	a.mu.Lock()
	a.followers[id] = f
	a.mu.Unlock()
	a.hmu.Lock()
	f.skipBacklog = a.wasHosted[id]
	f.skipUntil = a.hostedUntil[id]
	a.hmu.Unlock()
	return f, nil
}

func itoa(i int) string { return strconv.Itoa(i) }
