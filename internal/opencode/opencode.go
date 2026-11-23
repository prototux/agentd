// Package opencode is an EXPERIMENTAL adapter for opencode V2 (owner decision 2026-11-23: "working in
// theory only"). opencode is not installed where it was written, so everything here follows the protocol
// reference docs/protocols/opencode.md (official docs and source, never run against a real opencode) and
// is tested only against fixtures written from those docs and a fake server
// (internal/testutil/fakeopencode).
//
// opencode keeps its sessions in a SQLite database that one HTTP server per user owns; its TUIs are
// clients of that server (§1). So agentd reads and drives sessions through the server's API only: the
// shared service found through $XDG_STATE_HOME/opencode/service.json (§2), else a private
// "opencode serve --stdio" that agentd starts when a prompt needs one (own.go). The durable session
// log gives following (parse.go), the global event stream gives approvals and questions, which go to the
// phone through the approval broker (approve.go). A session that another opencode server runs (a
// --standalone TUI) is never driven through agentd's server (live.go, S8); its TUI is typed into by tmux
// between turns (drive.go).
package opencode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// Name is the provider name.
const Name = "opencode"

const (
	idPrefix     = "ses_" // session ids (§3)
	untitled     = "opencode session"
	listPage     = 100
	listMax      = 1000
	historyFetch = 200
)

// Options configures the adapter.
type Options struct {
	// DataDir is opencode's data directory ($XDG_DATA_HOME/opencode, ~/.local/share/opencode): only its
	// existence is checked (Available), the database in it is not read.
	DataDir string
	// StateDir holds service.json, the shared service's registration ($XDG_STATE_HOME/opencode).
	StateDir string
	Proc     procscan.Scanner
	// ProcTTL caches the process scan and the service check (default 1 s).
	ProcTTL time.Duration

	Bin             string   // "opencode", for agentd's own server
	HostEnv         []string // extra environment of agentd's own server
	IdleTimeout     time.Duration
	ApprovalTimeout time.Duration
	DefaultCwd      string
	// StartTimeout bounds the start of agentd's own server (default 30 s).
	StartTimeout time.Duration
	// KeyDelay is the pause between typed text and Enter in a TUI (default 100 ms).
	KeyDelay time.Duration
	// HTTP is the client for the API (default: no proxy, the servers are local).
	HTTP   *http.Client
	Broker *approval.Broker
	Tmux   *inject.Tmux
	Log    *slog.Logger
}

func xdg(env, fallback string) string {
	if d := os.Getenv(env); filepath.IsAbs(d) {
		return filepath.Join(d, "opencode")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, fallback, "opencode")
}

// DefaultDataDir is $XDG_DATA_HOME/opencode, else ~/.local/share/opencode.
func DefaultDataDir() string { return xdg("XDG_DATA_HOME", filepath.Join(".local", "share")) }

// DefaultStateDir is $XDG_STATE_HOME/opencode, else ~/.local/state/opencode.
func DefaultStateDir() string { return xdg("XDG_STATE_HOME", filepath.Join(".local", "state")) }

// Available reports whether opencode is on this machine: its executable on PATH (agentd's own server) or
// its data directory (sessions to follow). When neither is there the adapter is not registered at all.
func Available(bin, dataDir string) bool {
	if _, err := exec.LookPath(cmp.Or(bin, "opencode")); err == nil {
		return true
	}
	fi, err := os.Stat(cmp.Or(dataDir, DefaultDataDir()))
	return err == nil && fi.IsDir()
}

type Adapter struct {
	opts Options

	mu       sync.Mutex
	svc      serviceCache
	procs    procCache
	own      *ownServer
	watchers map[string]context.CancelFunc // by server key
	asks     map[string]*ask               // pending approvals, by opencode request id
	driven   map[string]bool               // sessions agentd created or prompted (their approvals time out with a reject)

	startMu sync.Mutex
	closed  bool
}

func New(opts Options) *Adapter {
	opts.DataDir = cmp.Or(opts.DataDir, DefaultDataDir())
	opts.StateDir = cmp.Or(opts.StateDir, DefaultStateDir())
	if opts.Proc.Root == "" {
		opts.Proc = procscan.Default
	}
	if opts.ProcTTL <= 0 {
		opts.ProcTTL = time.Second
	}
	opts.Bin = cmp.Or(opts.Bin, "opencode")
	if opts.DefaultCwd == "" {
		opts.DefaultCwd, _ = os.UserHomeDir()
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 30 * time.Second
	}
	if opts.KeyDelay <= 0 {
		opts.KeyDelay = 100 * time.Millisecond
	}
	if opts.HTTP == nil {
		opts.HTTP = &http.Client{Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute}}
	}
	return &Adapter{opts: opts, watchers: map[string]context.CancelFunc{}, asks: map[string]*ask{}, driven: map[string]bool{}}
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) log() *slog.Logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return slog.Default()
}

// --- finding a server (§2) ---

var errNoServer = provider.ConflictError("No opencode server is running (start opencode, or send a prompt so agentd starts its own)")

// serviceFile is service.json: {id?, version?, url, pid, password?}, mode 0600.
type serviceFile struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	URL      string `json:"url"`
	PID      int    `json:"pid"`
	Password string `json:"password"`
}

type serviceCache struct {
	checked time.Time
	mod     time.Time
	size    int64
	srv     *server // nil: no usable service
	reason  string  // why not, logged once per change
}

// shared returns the user's shared service when its registration file names a live V2 server: the
// answer of GET /api/info must carry the registered pid (and version), as opencode's own clients check.
func (a *Adapter) shared(ctx context.Context) *server {
	path := filepath.Join(a.opts.StateDir, "service.json")
	fi, statErr := os.Stat(path)
	a.mu.Lock()
	c := a.svc
	fresh := time.Since(c.checked) < a.opts.ProcTTL
	a.mu.Unlock()
	if statErr == nil && fresh && c.mod.Equal(fi.ModTime()) && c.size == fi.Size() {
		return c.srv
	}
	if statErr != nil && fresh && c.srv == nil {
		return nil
	}
	c = serviceCache{checked: time.Now()}
	if statErr == nil {
		c.mod, c.size = fi.ModTime(), fi.Size()
		c.srv, c.reason = a.checkService(ctx, path)
	}
	a.mu.Lock()
	old := a.svc
	a.svc = c
	a.mu.Unlock()
	if c.reason != "" && c.reason != old.reason {
		a.log().Info("opencode service not used", "file", path, "reason", c.reason)
	}
	if old.srv != nil && (c.srv == nil || old.srv.key() != c.srv.key()) {
		a.serverGone(old.srv)
	}
	if c.srv != nil {
		a.watch(c.srv)
	}
	return c.srv
}

func (a *Adapter) checkService(ctx context.Context, path string) (*server, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err.Error()
	}
	var f serviceFile
	if json.Unmarshal(b, &f) != nil || f.PID <= 0 || f.URL == "" {
		return nil, "unreadable registration"
	}
	u, err := url.Parse(f.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "not an http URL"
	}
	srv := &server{url: strings.TrimRight(f.URL, "/"), password: f.Password, pid: f.PID, version: f.Version, hc: a.opts.HTTP}
	got, err := srv.info(ctx)
	switch {
	case err != nil:
		return nil, "GET /api/info: " + err.Error()
	case got.PID != f.PID:
		return nil, "stale registration (pid differs)"
	case f.Version != "" && got.Version != f.Version:
		return nil, "stale registration (version differs)"
	case !isV2(got.Version):
		return nil, "opencode " + got.Version + " is not V2 (only the V2 API is implemented)"
	}
	srv.version = got.Version
	return srv, ""
}

func isV2(version string) bool { return strings.HasPrefix(strings.TrimPrefix(version, "v"), "2.") }

// primary is the server for listing and new sessions: the shared service, else agentd's own when it runs.
func (a *Adapter) primary(ctx context.Context) *server {
	if s := a.shared(ctx); s != nil {
		return s
	}
	return a.ownServer()
}

// serverFor is the server that runs a session: agentd's own for the sessions it created or drove there
// while it runs, else the primary one.
func (a *Adapter) serverFor(ctx context.Context, id string) (*server, error) {
	a.mu.Lock()
	o := a.own
	a.mu.Unlock()
	if o != nil && o.has(id) {
		if s := o.server(); s != nil {
			return s, nil
		}
	}
	if s := a.primary(ctx); s != nil {
		return s, nil
	}
	return nil, errNoServer
}

// contested reports whether a session agentd's own server runs is also reachable through the shared
// service (the one last seen by shared): two servers could run it.
func (a *Adapter) contested(id string) bool {
	a.mu.Lock()
	o, shared := a.own, a.svc.srv
	a.mu.Unlock()
	return o != nil && shared != nil && o.server() != nil && o.has(id)
}

// --- sessions ---

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func (si sessionInfo) cwd() string {
	if si.Subpath != "" && si.Location.Directory != "" {
		return filepath.Join(si.Location.Directory, si.Subpath)
	}
	return si.Location.Directory
}

func (si sessionInfo) updated() time.Time { return msTime(max(si.Time.Updated, si.Time.Created)) }

// session describes one session. active is what the server runs now; procs the opencode processes
// outside it.
func (a *Adapter) session(si sessionInfo, active map[string]bool, procs procInfo) provider.Session {
	s := provider.Session{ID: si.ID, Provider: Name, Title: cmp.Or(strings.TrimSpace(si.Title), untitled), Cwd: si.cwd(),
		Updated: si.updated(), Status: event.SessionIdle, Experimental: true}
	if pid, ok := procs.terminal[si.ID]; ok {
		// Run by another opencode server (a --standalone TUI): its busy and idle times are in the shared
		// database [I], its approvals are not.
		s.Liveness, s.PID = provider.Terminal, pid
		if si.Time.Busy > si.Time.Idle {
			s.Status = event.SessionBusy
		}
		s.Drive = provider.Drive{Prompt: provider.DriveNone}
		if _, ok := a.pane(pid); ok {
			s.Drive = provider.Drive{Prompt: provider.DriveTmux, CanAbort: true}
		}
		return s
	}
	if a.contested(si.ID) {
		// agentd's own server runs it and the shared service is up as well, on the same database: a TUI
		// of the shared service may open it too, so it is not driven from here until the own server has
		// handed over (it ends once its turns are done, idleLoop) or the user says so (force, S8).
		s.Liveness, s.Drive = provider.Unknown, provider.Drive{Prompt: provider.DriveNone}
		if active[si.ID] {
			s.Status = event.SessionBusy
		}
		return s
	}
	if procs.foreignServer {
		// Another opencode server runs on this database and may run this session: agentd's server must
		// not run it too unless the user says so (force).
		s.Liveness, s.Drive = provider.Unknown, provider.Drive{Prompt: provider.DriveNone}
		if active[si.ID] {
			s.Status = event.SessionBusy
		}
		return s
	}
	// On a server agentd reaches: the server hosts it, and every client of that server (TUIs included)
	// sees what agentd sends (provisional answer to §9 decision 2: no new liveness or drive value).
	s.Liveness = provider.Hosted
	broker := a.opts.Broker != nil
	s.Drive = provider.Drive{Prompt: provider.DriveHosted, CanApprove: broker, CanAnswer: broker, CanAbort: true}
	if active[si.ID] {
		s.Status = event.SessionBusy
	}
	if broker && a.opts.Broker.Pending(si.ID) {
		s.Status = event.SessionAwaiting
	}
	return s
}

func (a *Adapter) Discover(ctx context.Context, opts provider.ListOptions) ([]provider.Session, error) {
	srv := a.primary(ctx)
	if srv == nil {
		return nil, nil // nothing to ask: the database is SQLite, which agentd does not read (§3)
	}
	a.touch(srv)
	want := listMax
	if opts.Limit > 0 {
		want = min(opts.Limit, listMax)
	}
	var infos []sessionInfo
	q := url.Values{"parentID": {"null"}, "order": {"desc"}, "archived": {"false"}}
	if opts.Cwd != "" {
		q.Set("directory", opts.Cwd)
	}
	for len(infos) < want {
		q.Set("limit", strconv.Itoa(min(listPage, want-len(infos))))
		var page struct {
			Data   []sessionInfo `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if err := srv.do(ctx, http.MethodGet, "/api/session", q, nil, &page); err != nil {
			return nil, err
		}
		for _, si := range page.Data {
			if si.ParentID != "" || si.Time.Archived > 0 || !provider.ValidID(si.ID) {
				continue // subagent sessions are children (§3), shown with their parent only
			}
			if opts.Cwd != "" && filepath.Clean(si.cwd()) != filepath.Clean(opts.Cwd) {
				continue
			}
			infos = append(infos, si)
		}
		if page.Cursor.Next == "" || len(page.Data) == 0 {
			break
		}
		q.Set("cursor", page.Cursor.Next)
	}
	active, _ := srv.active(ctx)
	procs := a.scan(ctx)
	out := make([]provider.Session, 0, len(infos))
	for _, si := range infos {
		out = append(out, a.session(si, active, procs))
	}
	slices.SortStableFunc(out, func(x, y provider.Session) int { return y.Updated.Compare(x.Updated) })
	if len(out) > want {
		out = out[:want]
	}
	return out, nil
}

// ours reports whether id can be an opencode session id at all, so a Claude or pi id never reaches it.
func ours(id string) bool { return strings.HasPrefix(id, idPrefix) && provider.ValidID(id) }

// lookup finds a session and the server it is on. found is false when no server knows it.
func (a *Adapter) lookup(ctx context.Context, id string) (s provider.Session, srv *server, found bool, err error) {
	if !ours(id) {
		return s, nil, false, nil
	}
	srv, err = a.serverFor(ctx, id)
	if err != nil {
		return s, nil, false, nil // no server: no session agentd can see
	}
	a.touch(srv)
	si, err := srv.session(ctx, id)
	if hasStatus(err, http.StatusNotFound) {
		return s, srv, false, nil
	}
	if err != nil {
		return s, srv, false, err
	}
	active, _ := srv.active(ctx)
	return a.session(si, active, a.scan(ctx)), srv, true, nil
}

func (a *Adapter) Lookup(ctx context.Context, id string) (provider.Session, bool, error) {
	s, _, ok, err := a.lookup(ctx, id)
	return s, ok, err
}

// message is the part of Session.Message.Info agentd reads (§4c).
type message struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Text    string          `json:"text"`
	Outcome string          `json:"outcome"`
	Content json.RawMessage `json:"content"`
	Time    struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

type contentPart struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	State json.RawMessage `json:"state"`
}

func (m message) parts() []contentPart {
	var out []contentPart
	_ = json.Unmarshal(m.Content, &out)
	return out
}

// assistantText joins the text parts of an assistant message.
func (m message) assistantText() string {
	var out []string
	for _, p := range m.parts() {
		if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n\n")
}

func (a *Adapter) History(ctx context.Context, id string, limit int) ([]provider.HistoryEntry, error) {
	out := []provider.HistoryEntry{}
	if !ours(id) {
		return out, nil
	}
	srv, err := a.serverFor(ctx, id)
	if err != nil {
		return out, nil
	}
	raws, err := srv.messages(ctx, id, historyFetch)
	if hasStatus(err, http.StatusNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for i := len(raws) - 1; i >= 0; i-- { // newest first on the wire
		var m message
		if json.Unmarshal(raws[i], &m) != nil {
			continue
		}
		switch m.Type {
		case "user":
			if strings.TrimSpace(m.Text) != "" {
				out = append(out, provider.HistoryEntry{Role: "user", Text: m.Text})
			}
		case "assistant":
			if t := m.assistantText(); t != "" {
				out = append(out, provider.HistoryEntry{Role: "assistant", Text: t})
			}
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// Raw returns the last messages as the server gives them, oldest first.
func (a *Adapter) Raw(ctx context.Context, id string, limit int) ([]any, error) {
	if !ours(id) {
		return nil, provider.ErrNotFound
	}
	srv, err := a.serverFor(ctx, id)
	if err != nil {
		return nil, provider.ErrNotFound
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	raws, err := srv.messages(ctx, id, limit)
	if hasStatus(err, http.StatusNotFound) {
		return nil, provider.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(raws))
	for i := len(raws) - 1; i >= 0; i-- {
		out = append(out, raws[i])
	}
	return out, nil
}

// Info reports the server's version and default model; no account (agentd reads no opencode
// credentials). Without a running server only the experimental marker is known.
func (a *Adapter) Info(ctx context.Context) provider.Info {
	out := provider.Info{Experimental: true}
	srv := a.primary(ctx)
	if srv == nil {
		return out
	}
	out.Version = srv.version
	var v struct {
		Data *modelRef `json:"data"`
		modelRef
	}
	if srv.do(ctx, http.MethodGet, "/api/model/default", nil, nil, &v) == nil { // shape [N]: both read
		m := cmp.Or(v.Data, &v.modelRef)
		out.Model = m.String()
	}
	return out
}

type modelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

func (m *modelRef) String() string {
	if m == nil || m.ID == "" {
		return ""
	}
	if m.ProviderID == "" {
		return m.ID
	}
	return m.ProviderID + "/" + m.ID
}

func (a *Adapter) Follow(ctx context.Context, id string) (provider.Follower, error) {
	if !ours(id) {
		return nil, provider.ErrNotFound
	}
	return &follower{a: a, id: id, parser: NewParser(id)}, nil
}

// Close stops the event watchers and ends agentd's own server.
func (a *Adapter) Close(grace time.Duration) {
	a.mu.Lock()
	a.closed = true
	o := a.own
	for k, cancel := range a.watchers {
		cancel()
		delete(a.watchers, k)
	}
	a.mu.Unlock()
	if o != nil {
		o.close(grace)
	}
}

var errClosed = errors.New("agentd is stopping")
