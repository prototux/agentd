// Package hermes is an EXPERIMENTAL adapter for Hermes Agent (NousResearch/hermes-agent; owner
// decision 2026-11-23: "working in theory only"). Hermes is not installed where it was written, so
// everything here follows the protocol reference docs/protocols/hermes.md (official docs and source at
// main@0f602c5f, never run against a real Hermes) and is tested only against fixtures written from that
// reference and a fake gateway (internal/testutil/fakehermes).
//
// One gateway daemon per profile is the only writer of every local session; the classic CLI, the TUI,
// Desktop and ACP are its clients over a loopback WebSocket (§1). So agentd is one more client of that
// gateway (path A of §8) and reads nothing on disk (the sessions are in SQLite): it lists sessions with
// session.list, follows them by polling session.transcript (parse.go), and hosts a session by attaching
// to it (session.resume) and submitting prompts, with its approvals and questions going to the phone
// through the approval broker (host.go). A session another client holds (a terminal) is never resumed,
// prompted or forked through the gateway, even though that would not fork it (S8, provisional, see
// decisions.md); its classic CLI is typed into by tmux between turns (drive.go).
package hermes

import (
	"cmp"
	"context"
	"errors"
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
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// Name is the provider name.
const Name = "hermes"

const (
	untitled     = "Hermes session"
	listPage     = 200 // session.list's cap per call (§3.2)
	listMax      = 1000
	transcriptPg = 500 // session.transcript's cap per call (§3.4)
	maxPages     = 40
)

// Options configures the adapter.
type Options struct {
	// Home is the Hermes profile directory ($HERMES_HOME, else ~/.hermes): its control socket is found
	// there and its existence makes the adapter available. Named profiles are not handled (§7.10).
	Home string
	Bin  string // "hermes", for "hermes gateway attach"
	// StartGateway lets a prompt start the profile's gateway when none runs ("hermes gateway attach
	// --start"), which may also start the owner's messaging adapters (§1.3). Off by default.
	StartGateway    bool
	HostEnv         []string // extra environment of the hermes CLI agentd runs
	IdleTimeout     time.Duration
	ApprovalTimeout time.Duration
	DefaultCwd      string
	// StartTimeout bounds "hermes gateway attach" (default 60 s, its own default).
	StartTimeout time.Duration
	// TTL caches the session listing, the live list and the process scan (default 1 s).
	TTL time.Duration
	// Retry is the pause after a failed connection before agentd tries again (default 5 s).
	Retry    time.Duration
	KeyDelay time.Duration // pause between typed text and Enter in a terminal (default 100 ms)
	Proc     procscan.Scanner
	Broker   *approval.Broker
	Tmux     *inject.Tmux
	Log      *slog.Logger
}

// DefaultHome is $HERMES_HOME, else ~/.hermes.
func DefaultHome() string {
	if d := os.Getenv("HERMES_HOME"); filepath.IsAbs(d) {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".hermes")
}

// Available reports whether Hermes is on this machine: its executable on PATH or its profile
// directory. When neither is there the adapter is not registered at all.
func Available(bin, home string) bool {
	if _, err := exec.LookPath(cmp.Or(bin, "hermes")); err == nil {
		return true
	}
	fi, err := os.Stat(cmp.Or(home, DefaultHome()))
	return err == nil && fi.IsDir()
}

// notImplemented is a 501 with its own text.
type notImplemented string

func (e notImplemented) Error() string        { return string(e) }
func (e notImplemented) Is(target error) bool { return target == provider.ErrNotImplemented }

var errNoGateway = provider.ConflictError("No Hermes gateway is running for this profile: start hermes in a terminal (agentd starts one only with --hermes-start-gateway)")

type Adapter struct {
	opts Options

	dialMu   sync.Mutex // one connection attempt at a time
	gw       *gateway
	failedAt time.Time
	failWhy  string

	mu       sync.Mutex
	stored   listCache
	liveRows liveCache
	procs    procCache
	subs     map[string]*sub      // agentd's own attachments (hosted sessions), by session id
	asks     map[string]*ask      // pending prompts on the phone, by prompt id
	ctrlC    map[string]time.Time // last Ctrl+C sent, by tmux pane
	isClosed bool
	reaping  bool
	stop     chan struct{}
}

func New(opts Options) *Adapter {
	opts.Home = cmp.Or(opts.Home, DefaultHome())
	if abs, err := filepath.Abs(opts.Home); err == nil {
		opts.Home = abs
	}
	opts.Bin = cmp.Or(opts.Bin, "hermes")
	if opts.DefaultCwd == "" {
		opts.DefaultCwd, _ = os.UserHomeDir()
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 60 * time.Second
	}
	if opts.TTL <= 0 {
		opts.TTL = time.Second
	}
	if opts.Retry <= 0 {
		opts.Retry = 5 * time.Second
	}
	if opts.KeyDelay <= 0 {
		opts.KeyDelay = 100 * time.Millisecond
	}
	if opts.Proc.Root == "" {
		opts.Proc = procscan.Default
	}
	return &Adapter{opts: opts, subs: map[string]*sub{}, asks: map[string]*ask{}, ctrlC: map[string]time.Time{}, stop: make(chan struct{})}
}

func (a *Adapter) Name() string { return Name }

func (a *Adapter) log() *slog.Logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return slog.Default()
}

// canonicalHome is the profile home as the gateway knows it (symlinks resolved).
func (a *Adapter) canonicalHome() string {
	if p, err := filepath.EvalSymlinks(a.opts.Home); err == nil {
		return p
	}
	return a.opts.Home
}

// current is the live connection, nil when there is none (no dial).
func (a *Adapter) current() *gateway {
	a.dialMu.Lock()
	defer a.dialMu.Unlock()
	if a.gw != nil && a.gw.alive() {
		return a.gw
	}
	return nil
}

// gateway returns a live connection, dialing one when needed. It never starts a gateway: without one
// it answers errNoGateway (start: see host).
func (a *Adapter) gateway(ctx context.Context) (*gateway, error) { return a.connect(ctx, false) }

func (a *Adapter) connect(ctx context.Context, start bool) (*gateway, error) {
	a.dialMu.Lock()
	defer a.dialMu.Unlock()
	if a.closed() {
		return nil, errClosed
	}
	if a.gw != nil && a.gw.alive() {
		return a.gw, nil
	}
	if !start && !a.failedAt.IsZero() && time.Since(a.failedAt) < a.opts.Retry {
		return nil, errNoGateway
	}
	g, why := a.dialOnce(ctx, start)
	if g == nil {
		if why != a.failWhy {
			a.log().Info("hermes gateway not reachable", "reason", why)
		}
		a.failedAt, a.failWhy = time.Now(), why
		if start {
			return nil, provider.ConflictError("The Hermes gateway could not be started: " + why)
		}
		return nil, errNoGateway
	}
	if a.failWhy != "" || a.gw != nil {
		a.log().Info("hermes gateway connected", "instance", g.instanceID)
	}
	a.gw, a.failedAt, a.failWhy = g, time.Time{}, ""
	go a.resubscribe(g)
	go func() {
		<-g.done
		a.gatewayGone(g)
	}()
	return g, nil
}

// dialOnce tries the control sockets, then the CLI (only when a socket was there and failed, or to
// start a gateway: a missing socket means no gateway, and the CLI costs a Python start).
func (a *Adapter) dialOnce(ctx context.Context, start bool) (*gateway, string) {
	var why []string
	cands := controlCandidates(a.opts.Home)
	for _, path := range cands {
		ep, err := viaControl(ctx, path, a.canonicalHome())
		if err == nil {
			var g *gateway
			if g, err = dial(ctx, ep, a.onEvent); err == nil {
				return g, ""
			}
		}
		why = append(why, err.Error())
	}
	if len(cands) == 0 {
		why = append(why, "no control socket in "+a.opts.Home)
	}
	if len(cands) > 0 || start {
		ep, err := a.viaCLI(ctx, start)
		if err == nil {
			var g *gateway
			if g, err = dial(ctx, ep, a.onEvent); err == nil {
				return g, ""
			}
		}
		why = append(why, err.Error())
	}
	return nil, strings.Join(why, "; ")
}

func (a *Adapter) closed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.isClosed
}

// --- sessions (§3.2) ---

// row is one session.list row (CanonicalSessionListRow).
type row struct {
	SessionID    string  `json:"session_id"`
	ID           string  `json:"id"`
	Title        string  `json:"title"`
	Source       string  `json:"source"`
	StartedAt    float64 `json:"started_at"`
	MessageCount int     `json:"message_count"`
	Running      bool    `json:"running"`
	Model        string  `json:"model"`
	Preview      string  `json:"preview"`
	Cwd          string  `json:"cwd"`
	LastActiveAt float64 `json:"last_active_at"`
}

func (r row) sid() string { return cmp.Or(r.SessionID, r.ID) }

func epoch(s float64) time.Time {
	if s <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(s*1e9))
}

func (r row) updated() time.Time { return epoch(max(r.LastActiveAt, r.StartedAt)) }

func (r row) title() string {
	if t := strings.TrimSpace(r.Title); t != "" {
		return t
	}
	if p := event.OneLine(r.Preview); p != "" {
		return event.Truncate(p, 80)
	}
	return untitled
}

type listCache struct {
	at   time.Time
	gw   *gateway
	rows []row
}

type liveCache struct {
	at   time.Time
	gw   *gateway
	rows map[string]row
}

type listResult struct {
	Sessions   []row   `json:"sessions"`
	NextCursor *string `json:"next_cursor"`
}

// live returns the sessions the gateway holds (scope live: not paged, internal sources skipped, §3.2),
// cached TTL. Followers ask it for every poll, so it is kept apart from the stored listing.
func (a *Adapter) live(ctx context.Context, g *gateway) (map[string]row, error) {
	a.mu.Lock()
	c := a.liveRows
	a.mu.Unlock()
	if c.gw == g && time.Since(c.at) < a.opts.TTL {
		return c.rows, nil
	}
	var res listResult
	if err := g.call(ctx, "session.list", map[string]any{"scope": "live", "picker": true, "limit": listPage}, &res); err != nil {
		return nil, err
	}
	c = liveCache{at: time.Now(), gw: g, rows: map[string]row{}}
	for _, r := range res.Sessions {
		if provider.ValidID(r.sid()) {
			c.rows[r.sid()] = r
		}
	}
	a.mu.Lock()
	a.liveRows = c
	a.mu.Unlock()
	return c.rows, nil
}

// listing returns the stored sessions (newest first, at most listMax, plus live ones not stored yet)
// and the live ones, cached TTL.
func (a *Adapter) listing(ctx context.Context, g *gateway) ([]row, map[string]row, error) {
	live, err := a.live(ctx, g)
	if err != nil {
		return nil, nil, err
	}
	a.mu.Lock()
	c := a.stored
	a.mu.Unlock()
	if c.gw == g && time.Since(c.at) < a.opts.TTL {
		return c.rows, live, nil
	}
	c = listCache{at: time.Now(), gw: g}
	seen := map[string]bool{}
	params := map[string]any{"scope": "stored", "picker": true, "limit": listPage}
	for range listMax / listPage {
		var res listResult
		if err := g.call(ctx, "session.list", params, &res); err != nil {
			return nil, nil, err
		}
		for _, r := range res.Sessions {
			if id := r.sid(); provider.ValidID(id) && !seen[id] { // pages may repeat a row (§3.2)
				seen[id] = true
				c.rows = append(c.rows, r)
			}
		}
		if res.NextCursor == nil || *res.NextCursor == "" || len(res.Sessions) == 0 {
			break
		}
		params["cursor"] = *res.NextCursor
	}
	for id, r := range live {
		if !seen[id] {
			c.rows = append(c.rows, r)
		}
	}
	slices.SortStableFunc(c.rows, func(x, y row) int { return y.updated().Compare(x.updated()) })
	a.mu.Lock()
	a.stored = c
	a.mu.Unlock()
	return c.rows, live, nil
}

// forgetListing drops the caches after agentd changed what the gateway holds.
func (a *Adapter) forgetListing() {
	a.mu.Lock()
	a.stored, a.liveRows = listCache{}, liveCache{}
	a.mu.Unlock()
}

// running reports whether the gateway runs a turn of the session now.
func (a *Adapter) running(ctx context.Context, g *gateway, id string) bool {
	live, err := a.live(ctx, g)
	return err == nil && live[id].Running
}

// session describes one row. Liveness (§6): agentd's own attachment is hosted; held by the gateway
// for another client (a terminal CLI or TUI, Desktop, a bot chat) is terminal; else ended.
func (a *Adapter) session(g *gateway, r row, live map[string]row, procs procInfo) provider.Session {
	id := r.sid()
	s := provider.Session{ID: id, Provider: Name, Title: r.title(), Cwd: r.Cwd, Updated: r.updated(), Status: event.SessionIdle,
		Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone}, Experimental: true}
	lr, isLive := live[id]
	if isLive {
		s.Cwd = cmp.Or(s.Cwd, lr.Cwd)
		if lr.Running {
			s.Status = event.SessionBusy
		}
	}
	if a.hosts(g, id) {
		s.Liveness = provider.Hosted
		broker := a.opts.Broker != nil
		s.Drive = provider.Drive{Prompt: provider.DriveHosted, CanApprove: broker, CanAnswer: broker, CanAbort: true}
		if broker && a.opts.Broker.Pending(id) {
			s.Status = event.SessionAwaiting
		}
		return s
	}
	if !isLive {
		return s
	}
	s.Liveness = provider.Terminal
	if pid, ok := procs.byID[id]; ok {
		s.PID = pid
		if _, ok := a.pane(pid); ok && !procs.tui[pid] {
			s.Drive = provider.Drive{Prompt: provider.DriveTmux, CanAbort: true}
		}
	}
	return s
}

func (a *Adapter) Discover(ctx context.Context, opts provider.ListOptions) ([]provider.Session, error) {
	g, err := a.gateway(ctx)
	if err != nil {
		return nil, nil // no gateway: nothing agentd can read (the store is SQLite, §1.4)
	}
	rows, live, err := a.listing(ctx, g)
	if err != nil {
		return nil, err
	}
	procs := a.scan(live)
	var out []provider.Session
	for _, r := range rows {
		if opts.Cwd != "" && filepath.Clean(r.Cwd) != filepath.Clean(opts.Cwd) {
			continue
		}
		out = append(out, a.session(g, r, live, procs))
		if opts.Limit > 0 && len(out) >= opts.Limit {
			break
		}
	}
	return out, nil
}

// lookup finds a session; found is false when the gateway does not know it (or none runs).
func (a *Adapter) lookup(ctx context.Context, id string) (provider.Session, *gateway, bool, error) {
	if !provider.ValidID(id) {
		return provider.Session{}, nil, false, nil
	}
	g, err := a.gateway(ctx)
	if err != nil {
		return provider.Session{}, nil, false, nil
	}
	rows, live, err := a.listing(ctx, g)
	if err != nil {
		return provider.Session{}, g, false, err
	}
	for _, r := range rows {
		if r.sid() == id {
			return a.session(g, r, live, a.scan(live)), g, true, nil
		}
	}
	// Older than the listing reaches, or hidden from it: ask for its transcript.
	var t transcriptPage
	err = g.call(ctx, "session.transcript", map[string]any{"session_id": id, "limit": 1}, &t)
	var re *rpcError
	if errors.As(err, &re) {
		return provider.Session{}, g, false, nil
	}
	if err != nil {
		return provider.Session{}, g, false, err
	}
	return a.session(g, row{SessionID: id}, live, a.scan(live)), g, true, nil
}

func (a *Adapter) Lookup(ctx context.Context, id string) (provider.Session, bool, error) {
	s, _, ok, err := a.lookup(ctx, id)
	return s, ok, err
}

// transcript reads a session's whole display transcript, oldest first (at most maxPages pages).
func (a *Adapter) transcript(ctx context.Context, id string) ([]transcriptRow, error) {
	g, err := a.gateway(ctx)
	if err != nil {
		return nil, provider.ErrNotFound
	}
	var out []transcriptRow
	params := map[string]any{"session_id": id, "limit": transcriptPg, "order": "oldest"}
	for range maxPages {
		var p transcriptPage
		if err := g.call(ctx, "session.transcript", params, &p); err != nil {
			var re *rpcError
			if errors.As(err, &re) {
				return nil, provider.ErrNotFound
			}
			return nil, err
		}
		if p.Reset {
			out = out[:0]
		}
		out = append(out, p.Rows...)
		if len(p.Rows) == 0 || p.NextCursor == "" {
			break
		}
		params["cursor"] = p.NextCursor
	}
	return out, nil
}

func (a *Adapter) History(ctx context.Context, id string, limit int) ([]provider.HistoryEntry, error) {
	out := []provider.HistoryEntry{}
	rows, err := a.transcript(ctx, id)
	if errors.Is(err, provider.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.RowKind != "" && r.RowKind != "message" || strings.TrimSpace(r.Text) == "" {
			continue
		}
		if r.Role == "user" || r.Role == "assistant" {
			out = append(out, provider.HistoryEntry{Role: r.Role, Text: r.Text})
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// Raw returns the last transcript rows as the gateway gives them, oldest first.
func (a *Adapter) Raw(ctx context.Context, id string, limit int) ([]any, error) {
	if !provider.ValidID(id) {
		return nil, provider.ErrNotFound
	}
	rows, err := a.transcript(ctx, id)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	if len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.raw)
	}
	return out, nil
}

// Info has the experimental marker only: the gateway reports no version or account in what §3.1
// documents, and agentd reads no Hermes configuration.
func (a *Adapter) Info(context.Context) provider.Info { return provider.Info{Experimental: true} }

func (a *Adapter) Follow(_ context.Context, id string) (provider.Follower, error) {
	if !provider.ValidID(id) {
		return nil, provider.ErrNotFound
	}
	return &follower{a: a, id: id, p: NewParser(id), seen: map[int64]bool{}}, nil
}

var errClosed = errors.New("agentd is stopping")

// Close detaches agentd's own sessions (a turn they run goes on in the gateway) and closes the
// connection.
func (a *Adapter) Close(grace time.Duration) {
	a.mu.Lock()
	if a.isClosed {
		a.mu.Unlock()
		return
	}
	a.isClosed = true
	close(a.stop)
	subs := a.subs
	a.subs = map[string]*sub{}
	var cancels []context.CancelFunc
	for _, as := range a.asks {
		cancels = append(cancels, as.cancel)
	}
	a.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	a.dialMu.Lock()
	g := a.gw
	a.dialMu.Unlock()
	if g == nil || !g.alive() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), max(grace, 100*time.Millisecond))
	defer cancel()
	for id, s := range subs {
		if s.gw == g {
			_ = g.call(ctx, "session.detach", map[string]any{"session_id": id, "subscription_id": s.subscriptionID}, nil)
		}
	}
	g.close()
}
