// Package hub keeps one message buffer per session (500 messages, monotonic ids per session), fans
// new messages out to /events subscribers and runs the followers that feed the
// buffers while someone watches a session.
package hub

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

const (
	// BufferSize is the ring buffer length per session (API reference §3).
	BufferSize = 500
	// hardLimit bounds a buffer that is kept above BufferSize to hold the start of a long turn.
	hardLimit = 5 * BufferSize
	// AgentBufferSize is the buffer of one agent's transcript (S11). An agent has no history fallback,
	// so its buffer holds the whole transcript up to this (about 2,500 tool calls); /messages says when
	// the start was dropped. It lives only while someone watches that agent.
	AgentBufferSize = 10 * BufferSize
	// subscriberQueue is how many messages a slow subscriber may lag before it is dropped
	// (it reconnects with needReplay and catches up from the buffer).
	subscriberQueue = 1024
)

// Entry is one buffered message with its id and wire JSON (without the id).
type Entry struct {
	ID   int64
	Msg  event.Message
	JSON []byte
}

// FollowerFunc returns the follower for a session id, or ok=false when no provider knows it yet.
type FollowerFunc func(ctx context.Context, id string) (f provider.Follower, ok bool, err error)

// Options tunes a Hub; zero values take the defaults.
type Options struct {
	PollInterval time.Duration // how often an active follower is polled (500 ms)
	Grace        time.Duration // how long a session keeps following after its last watcher (60 s)
	Retry        time.Duration // how long to wait before asking FollowerFunc again for an unknown id (5 s)
	Log          *slog.Logger
	// Agents gives the subagent tracker of a session (S11); nil: no session has agents.
	Agents AgentsFunc
	// AgentPoll is how often a watched session's agents are polled, and so the most often one agent's
	// update is sent (1 s).
	AgentPoll time.Duration
}

type Hub struct {
	opts     Options
	follower FollowerFunc

	mu       sync.Mutex
	sessions map[string]*session
	watches  map[string]*agentWatch // by session id: subagents and workflow runs
}

type session struct {
	id string

	// Guarded by Hub.mu.
	// nextID counts this session's messages. Per session, ids replay the same after a restart: the
	// transcript parses into the same messages in the same order, so a client sees duplicates of
	// what it has, and any difference shows as an id it knows with other content (a reset), never
	// as a second copy under higher ids.
	nextID    int64
	entries   []Entry
	subs      map[*Subscription]struct{}
	turnStart int64 // id of the message that opened the turn in progress; 0 when idle
	lastState string
	watchers  int // open subscriptions
	lastTouch time.Time
	polling   bool
	stop      context.CancelFunc

	// initMu serialises follower creation and the synchronous first poll.
	initMu    sync.Mutex
	follower  provider.Follower
	lastRetry time.Time
}

func New(follower FollowerFunc, opts Options) *Hub {
	if opts.PollInterval <= 0 {
		opts.PollInterval = 500 * time.Millisecond
	}
	if opts.Grace <= 0 {
		opts.Grace = time.Minute
	}
	if opts.Retry <= 0 {
		opts.Retry = 5 * time.Second
	}
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	if opts.AgentPoll <= 0 {
		opts.AgentPoll = time.Second
	}
	return &Hub{opts: opts, follower: follower, sessions: map[string]*session{}, watches: map[string]*agentWatch{}}
}

func (h *Hub) get(id string) *session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.getLocked(id)
}

func (h *Hub) getLocked(id string) *session {
	s := h.sessions[id]
	if s == nil {
		s = &session{id: id, subs: map[*Subscription]struct{}{}}
		h.sessions[id] = s
	}
	return s
}

// Publish appends messages to a session's buffer and sends them to its subscribers.
func (h *Hub) Publish(id string, msgs ...event.Message) {
	h.publish(h.get(id), msgs)
}

func (h *Hub) publish(s *session, msgs []event.Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range msgs {
		if st, ok := m.(event.Status); ok && (st.State == event.StateBusy || st.State == event.StateIdle) {
			if st.State == s.lastState {
				continue // followers may report the same state from two sources
			}
			s.lastState = st.State
		}
		data, err := event.Encode(m, 0)
		if err != nil {
			h.opts.Log.Error("encode message", "session", s.id, "type", m.Type(), "err", err)
			continue
		}
		s.nextID++
		e := Entry{ID: s.nextID, Msg: m, JSON: data}
		h.trackTurn(s, e)
		s.entries = append(s.entries, e)
		h.evict(s)
		for sub := range s.subs {
			select {
			case sub.ch <- e:
			default:
				h.dropLocked(s, sub)
			}
		}
	}
}

// trackTurn remembers where the turn in progress starts, so eviction keeps it whole.
func (h *Hub) trackTurn(s *session, e Entry) {
	switch m := e.Msg.(type) {
	case event.UserPrompt:
		if s.turnStart == 0 {
			s.turnStart = e.ID
		}
	case event.Status:
		switch m.State {
		case event.StateBusy:
			if s.turnStart == 0 {
				s.turnStart = e.ID
			}
		case event.StateIdle:
			s.turnStart = 0
		}
	}
}

// evict trims the buffer to BufferSize, except that the start of the turn in progress is kept (up to
// hardLimit) so a client joining mid-turn sees the whole turn.
func (h *Hub) evict(s *session) {
	size, hard := BufferSize, hardLimit
	if _, _, agent := SplitAgentKey(s.id); agent {
		size, hard = AgentBufferSize, AgentBufferSize
	}
	n := 0
	for len(s.entries)-n > size {
		if s.turnStart != 0 && s.entries[n].ID >= s.turnStart && len(s.entries)-n <= hard {
			break
		}
		n++
	}
	if n > 0 {
		s.entries = append(s.entries[:0:0], s.entries[n:]...)
	}
}

// State is the session state the buffer implies: awaiting while a permission or question is open,
// busy inside a turn, idle otherwise. ok is false when the buffer has no turn information.
func (h *Hub) State(id string) (state string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		return event.SessionIdle, false
	}
	pending := 0
	for _, e := range s.entries {
		switch e.Msg.(type) {
		case event.PermissionRequest, event.UserQuestion:
			pending++
		case event.PermissionResult, event.QuestionAnswer:
			pending = max(0, pending-1)
		case event.Result:
			pending = 0
		case event.Status:
			if e.Msg.(event.Status).State == event.StateIdle {
				pending = 0
			}
		}
	}
	switch {
	case s.lastState == "":
		return event.SessionIdle, false
	case pending > 0:
		return event.SessionAwaiting, true
	case s.lastState == event.StateBusy:
		return event.SessionBusy, true
	}
	return event.SessionIdle, true
}

// After returns the buffered messages with an id above after.
func (h *Hub) After(id string, after int64) []Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	if s == nil {
		return nil
	}
	var out []Entry
	for _, e := range s.entries {
		if e.ID > after {
			out = append(out, e)
		}
	}
	return out
}

// Subscription is one /events client.
type Subscription struct {
	ch     chan Entry
	closed bool
	h      *Hub
	s      *session
}

// C delivers new messages. It is closed when the subscriber fell too far behind.
func (sub *Subscription) C() <-chan Entry { return sub.ch }

// Close ends the subscription.
func (sub *Subscription) Close() {
	sub.h.mu.Lock()
	defer sub.h.mu.Unlock()
	sub.h.dropLocked(sub.s, sub)
}

func (h *Hub) dropLocked(s *session, sub *Subscription) {
	if sub.closed {
		return
	}
	sub.closed = true
	delete(s.subs, sub)
	close(sub.ch)
	s.watchers--
	s.lastTouch = time.Now()
	// A session that never had a message and is not followed (an id no provider knows) is forgotten,
	// so clients cannot grow the map with made-up ids. One that had messages keeps its id counter.
	if s.watchers == 0 && s.nextID == 0 && !s.polling && h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
}

// Subscribe opens a subscription and returns the current buffer with it, atomically, so nothing is
// missed or sent twice between the replay and the live messages. It also starts following the session.
func (h *Hub) Subscribe(ctx context.Context, id string) (*Subscription, []Entry) {
	h.mu.Lock()
	s := h.getLocked(id)
	s.watchers++ // counted at once: the session cannot be forgotten while this subscription opens
	h.mu.Unlock()
	h.ensureFollowing(ctx, s)
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := &Subscription{ch: make(chan Entry, subscriberQueue), h: h, s: s}
	s.subs[sub] = struct{}{}
	return sub, append([]Entry(nil), s.entries...)
}

// Touch starts (or keeps) following a session for a polling client (/messages): it runs for the grace
// period after the last touch. The first touch loads the backlog before it returns.
func (h *Hub) Touch(ctx context.Context, id string) {
	s := h.get(id)
	h.ensureFollowing(ctx, s)
	h.mu.Lock()
	s.lastTouch = time.Now()
	h.mu.Unlock()
}

// ensureFollowing creates the follower and starts the polling loop if it is not running. Whenever the
// loop is not running the caller polls once itself, so the buffer holds everything the session wrote
// (the backlog, or what it wrote while nobody watched) before the caller reads it or a host starts.
func (h *Hub) ensureFollowing(ctx context.Context, s *session) {
	s.initMu.Lock()
	if s.follower == nil && h.follower != nil && time.Since(s.lastRetry) >= h.opts.Retry {
		s.lastRetry = time.Now()
		f, ok, err := h.follower(ctx, s.id)
		switch {
		case err != nil:
			h.opts.Log.Warn("follow session", "session", s.id, "err", err)
		case ok:
			s.follower = f
		}
	}
	if s.follower != nil {
		h.mu.Lock()
		running := s.polling
		h.mu.Unlock()
		if !running {
			h.pollOnce(ctx, s)
		}
	}
	f := s.follower
	s.initMu.Unlock()
	if f == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.lastTouch = time.Now()
	if s.polling {
		return
	}
	loopCtx, cancel := context.WithCancel(context.Background())
	s.polling, s.stop = true, cancel
	go h.loop(loopCtx, s)
}

func (h *Hub) pollOnce(ctx context.Context, s *session) {
	msgs, err := s.follower.Poll(ctx)
	if err != nil {
		h.opts.Log.Warn("poll session", "session", s.id, "err", err)
	}
	if len(msgs) > 0 {
		h.publish(s, msgs)
	}
}

// loop polls the follower until nobody has watched the session for the grace period.
func (h *Hub) loop(ctx context.Context, s *session) {
	t := time.NewTicker(h.opts.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.mu.Lock()
		idle := s.watchers == 0 && time.Since(s.lastTouch) > h.opts.Grace
		if idle {
			s.polling = false
			s.stop()
			// An agent's stream is forgotten with its buffer: it is rebuilt from the transcript, with the
			// same ids, when someone watches it again (memory stays bounded by the watched agents).
			if _, _, agent := SplitAgentKey(s.id); agent && h.sessions[s.id] == s {
				delete(h.sessions, s.id)
			}
		}
		h.mu.Unlock()
		if idle {
			return
		}
		s.initMu.Lock()
		h.pollOnce(ctx, s)
		s.initMu.Unlock()
	}
}

// Following reports whether a session's follower loop runs (for tests and /debug).
func (h *Hub) Following(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.sessions[id]
	return s != nil && s.polling
}

// FollowedSessions lists the sessions whose follower loop runs.
func (h *Hub) FollowedSessions() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for id, s := range h.sessions {
		if s.polling {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// Close stops every follower loop.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sessions {
		if s.polling {
			s.polling = false
			s.stop()
		}
	}
	for _, w := range h.watches {
		if w.polling {
			w.polling = false
			w.stop()
		}
	}
}
