// Package provider defines what agentd needs from each coding agent (Claude Code, pi, and the
// experimental Codex, opencode and Hermes) and the registry that maps the API's provider names onto
// adapters.
package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/event"
)

// Liveness says whether a session has a live process and who runs it.
type Liveness string

const (
	Hosted   Liveness = "hosted"   // agentd runs the process
	Terminal Liveness = "terminal" // live in a terminal agentd does not own
	Ended    Liveness = "ended"    // no live process
	Unknown  Liveness = "unknown"
)

// Drive methods: how a prompt can reach the session.
const (
	DriveHosted   = "hosted"
	DriveTmux     = "tmux"
	DrivePTY      = "pty" // typed into the pty of agentd's relay ("agentd claude|pi" outside tmux)
	DriveInbox    = "inbox"
	DriveStopHook = "stophook"
	DriveNone     = "none"
)

// Drive is what the app can do with a session right now.
type Drive struct {
	// Prompt is one of the Drive* methods.
	Prompt     string
	CanApprove bool // permission requests can be answered
	CanAnswer  bool // questions can be answered
	CanAbort   bool // the running turn can be interrupted
}

// Session is one session as listed by an adapter.
type Session struct {
	ID       string
	Provider string // canonical adapter name
	Title    string
	Cwd      string
	// Updated is the last activity (transcript modification time).
	Updated time.Time
	// Status is idle, busy or awaiting.
	Status   string
	Liveness Liveness
	Drive    Drive
	// PID of the live process, 0 when none or unknown.
	PID int
	// Path of the transcript file.
	Path string
	// Experimental marks a session of an adapter written from documentation only, never run against
	// the real agent (Codex, opencode, Hermes: owner decision 2026-11-23).
	Experimental bool
}

// HistoryEntry is one /sessions/:id/history item.
type HistoryEntry struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

// ListOptions filters Discover.
type ListOptions struct {
	Cwd   string // only sessions in this directory, when set
	Limit int    // at most this many, newest first; <= 0 means no limit
}

// Follower turns a session's native record stream into messages. The hub calls Poll periodically while
// someone watches the session and keeps the Follower between watching periods, so a session is never
// replayed twice.
type Follower interface {
	// Poll returns the messages that appeared since the previous call. The first call returns the backlog.
	Poll(ctx context.Context) ([]event.Message, error)
}

// PromptRequest is the body of POST /prompt, minus the provider.
type PromptRequest struct {
	Text      string
	SessionID string
	Cwd       string
	// Force hosts a session whose liveness is unknown (it may run in a terminal agentd cannot see). It
	// never hosts one known to run in a terminal (S8: two processes on one transcript): see Hostable.
	// Fork hosts a copy under a new id and leaves the original alone.
	Force bool
	Fork  bool
	// Model is passed to a newly started process (agentd extension; empty = the agent's default).
	Model string
	// Drive asks for one terminal delivery method (tmux, inbox, stophook) instead of the best one
	// (agentd extension).
	Drive string
}

// Sink receives the messages that do not come from a Follower: hosted processes and hook calls
// publish what they see as it happens. The hub implements it.
type Sink interface {
	Publish(id string, msgs ...event.Message)
	// Touch starts following a session and loads its backlog before it returns, so messages published
	// afterwards come after the history.
	Touch(ctx context.Context, id string)
}

// Adapter is one coding agent. Methods that drive a session return ErrNotImplemented when the agent
// cannot do it at all.
type Adapter interface {
	// Name is the canonical provider name ("claude", "pi").
	Name() string
	// Discover lists sessions newest first, with liveness and status filled in.
	Discover(ctx context.Context, opts ListOptions) ([]Session, error)
	// Lookup finds one session by id; ok is false when the adapter does not know it.
	Lookup(ctx context.Context, id string) (s Session, ok bool, err error)
	// Follow returns a follower for a known session.
	Follow(ctx context.Context, id string) (Follower, error)
	// History returns the last limit user/assistant text entries.
	History(ctx context.Context, id string, limit int) ([]HistoryEntry, error)
	// Raw returns the last limit native records, for /debug/thread.
	Raw(ctx context.Context, id string, limit int) ([]any, error)
	// Info describes the agent for /info.
	Info(ctx context.Context) Info

	Prompt(ctx context.Context, req PromptRequest) (sessionID string, err error)
	Interrupt(ctx context.Context, id string) error
	// Permission and Question answer the pending request reqID (its toolUseId), or the only pending
	// one when reqID is empty.
	Permission(ctx context.Context, id, reqID, decision string) error
	Question(ctx context.Context, id, reqID string, answers map[string]string) error
}

// Info is the provider part of /info.
type Info struct {
	Email, Organization, SubscriptionType string
	Model, Version                        string
	// Experimental: see Session.Experimental.
	Experimental bool
}

var (
	ErrNotFound       = errors.New("Session not found")
	ErrNotImplemented = errors.New("driving not implemented yet")
	// ErrSessionLive refuses to drive a session that a terminal owns: driving it would fork it.
	ErrSessionLive = errors.New("Session is running in a terminal and cannot be driven")
)

// Hostable says whether a session may be started as a hosted process (resumed under its id): an
// ended or hosted one yes; one live in a terminal never, with or without force (ErrSessionLive); one
// of unknown liveness only with force.
func Hostable(s Session, force bool) error {
	switch {
	case s.Liveness == Terminal:
		return ErrSessionLive
	case s.Liveness == Unknown && !force:
		return ConflictError("Session may be running in a terminal (liveness unknown): send force to resume it anyway")
	}
	return nil
}

// RequestError is a driving call that cannot apply to the session as it is (nothing pending, a
// decision that was not offered): 400 with its text.
type RequestError string

func (e RequestError) Error() string { return string(e) }

// ConflictError refuses to drive a live session in a way it does not support: 409 with code
// session_live, like ErrSessionLive.
type ConflictError string

func (e ConflictError) Error() string { return string(e) }

// ValidID reports whether id can name a session: letters, digits, '-' and '_' (UUIDs and pi's ids),
// up to 128 characters. Anything else is no session; checking it once keeps ids out of file paths and
// glob patterns ('*', '?' and '[' would match other sessions' files).
func ValidID(id string) bool {
	if id == "" || len(id) > 128 || id[0] == '-' || id[0] == '_' {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// StaleError answers a decision that cannot be matched to exactly one pending request (the one it
// names has ended, or several are pending and it names none): 409 with code request_not_pending.
type StaleError string

func (e StaleError) Error() string { return string(e) }

// UnsupportedError is returned for a provider name the API accepts but agentd cannot serve here: one agentd
// has an adapter for whose tool is not installed on this machine, or one it has no adapter for.
type UnsupportedError struct{ Name string }

func (e UnsupportedError) Error() string {
	if slices.ContainsFunc(Known, func(k Descriptor) bool { return k.Name == e.Name }) {
		return fmt.Sprintf("Provider %q is not installed on this machine", e.Name)
	}
	return fmt.Sprintf("Provider %q is not supported by agentd yet", e.Name)
}

// UnknownError is a provider name the API does not accept at all.
type UnknownError struct {
	Name      string
	Supported []string
}

func (e UnknownError) Error() string {
	return fmt.Sprintf("Unsupported provider %q. Supported providers: %s", e.Name, strings.Join(e.Supported, ", "))
}

// Registry maps provider names to adapters.
type Registry struct {
	adapters map[string]Adapter
	order    []string          // registration order, for merged listings
	aliases  map[string]string // alias -> canonical name
	planned  []string          // names accepted by the API but not served yet
}

func NewRegistry() *Registry {
	return &Registry{adapters: map[string]Adapter{}, aliases: map[string]string{}}
}

func (r *Registry) Register(a Adapter, aliases ...string) {
	r.adapters[a.Name()] = a
	r.order = append(r.order, a.Name())
	for _, al := range aliases {
		r.aliases[al] = a.Name()
	}
}

// Plan declares a provider name the API accepts but has no adapter yet (codex, ...).
func (r *Registry) Plan(names ...string) { r.planned = append(r.planned, names...) }

// Accepted lists every name the provider guard lets through, in a stable order.
func (r *Registry) Accepted() []string {
	var out []string
	out = append(out, r.order...)
	for al := range r.aliases {
		out = append(out, al)
	}
	out = append(out, r.planned...)
	slices.Sort(out)
	return slices.Compact(out)
}

// Check validates a provider name from a request: nil for "" or a served name, UnsupportedError for a
// planned one, UnknownError otherwise.
func (r *Registry) Check(name string) error {
	if name == "" {
		return nil
	}
	if _, err := r.Get(name); err == nil {
		return nil
	}
	if slices.Contains(r.planned, name) {
		return UnsupportedError{name}
	}
	return UnknownError{Name: name, Supported: r.Accepted()}
}

// Get returns the adapter for a name or alias.
func (r *Registry) Get(name string) (Adapter, error) {
	if c, ok := r.aliases[name]; ok {
		name = c
	}
	if a, ok := r.adapters[name]; ok {
		return a, nil
	}
	if slices.Contains(r.planned, name) {
		return nil, UnsupportedError{name}
	}
	return nil, UnknownError{Name: name, Supported: r.Accepted()}
}

// All returns the adapters in registration order.
func (r *Registry) All() []Adapter {
	out := make([]Adapter, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.adapters[n])
	}
	return out
}

// Find looks a session up, trying the named provider first and then the others: clients pass the
// provider they believe a session has, and a wrong guess should not hide it.
func (r *Registry) Find(ctx context.Context, preferred, id string) (Adapter, Session, error) {
	if !ValidID(id) {
		return nil, Session{}, ErrNotFound
	}
	adapters := r.All()
	if preferred != "" {
		if a, err := r.Get(preferred); err == nil {
			adapters = slices.DeleteFunc(adapters, func(x Adapter) bool { return x.Name() == a.Name() })
			adapters = append([]Adapter{a}, adapters...)
		}
	}
	var firstErr error
	for _, a := range adapters {
		s, ok, err := a.Lookup(ctx, id)
		if err != nil {
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		if ok {
			return a, s, nil
		}
	}
	if firstErr != nil {
		return nil, Session{}, firstErr
	}
	return nil, Session{}, ErrNotFound
}
