package hub

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

// Subagents and workflow runs (S11) travel on a channel of their own beside a session's messages:
// agent_update and workflow_update are state, not history. They never enter the ring buffer, so its
// ids, replay and eviction stay what every client already knows, and only /events clients that ask
// for them (agents=1) get them: the current state of every agent and run when they connect, then each
// change. A tracker is polled while such a client is connected or GET /agents was called within the
// grace period, at most once per AgentPoll, which also coalesces the updates of a busy agent.
//
// One agent's transcript is followed as a session of its own under AgentKey(session, agent), with its
// own buffer and ids; that session is forgotten (buffer and follower) when its grace period ends, so
// memory stays bounded by the agents someone watches.

// AgentsFunc returns the agent tracker of a session id; ok=false (and no error) when its provider has
// none. An error, provider.ErrNotFound included (a session not listed yet), is asked again later.
type AgentsFunc func(ctx context.Context, id string) (t provider.AgentTracker, ok bool, err error)

const agentKeySep = "/" // never in a session or agent id (provider.ValidID)

// AgentKey is the hub id of one agent's transcript stream.
func AgentKey(sessionID, agentID string) string { return sessionID + agentKeySep + agentID }

// SplitAgentKey reverses AgentKey.
func SplitAgentKey(key string) (sessionID, agentID string, ok bool) {
	return strings.Cut(key, agentKeySep)
}

type agentWatch struct {
	id string

	// Guarded by Hub.mu.
	subs      map[*AgentSubscription]struct{}
	agents    []event.Agent
	workflows []event.Workflow
	sent      map[string][]byte // the last update sent per agent ("a"+id) and run ("w"+runId)
	order     []string          // keys of sent in snapshot order
	lastTouch time.Time
	polling   bool
	stop      context.CancelFunc

	initMu    sync.Mutex
	tracker   provider.AgentTracker
	lastRetry time.Time
	none      bool // the session's provider has no tracker: never asked again
}

// AgentSubscription is one agents=1 /events client.
type AgentSubscription struct {
	ch     chan []byte
	closed bool
	h      *Hub
	w      *agentWatch
}

// C delivers encoded agent_update and workflow_update messages; it is closed when the client fell too
// far behind (it reconnects and gets the current state again).
func (sub *AgentSubscription) C() <-chan []byte { return sub.ch }

// Close ends the subscription.
func (sub *AgentSubscription) Close() {
	sub.h.mu.Lock()
	defer sub.h.mu.Unlock()
	sub.h.dropAgentsLocked(sub)
}

func (h *Hub) dropAgentsLocked(sub *AgentSubscription) {
	if sub.closed {
		return
	}
	sub.closed = true
	delete(sub.w.subs, sub)
	close(sub.ch)
	sub.w.lastTouch = time.Now()
	// A session without a tracker (pi) has no loop to forget it: do it now.
	if len(sub.w.subs) == 0 && !sub.w.polling && h.watches[sub.w.id] == sub.w {
		delete(h.watches, sub.w.id)
	}
}

func (h *Hub) watchLocked(id string) *agentWatch {
	w := h.watches[id]
	if w == nil {
		w = &agentWatch{id: id, subs: map[*AgentSubscription]struct{}{}, sent: map[string][]byte{}}
		h.watches[id] = w
	}
	return w
}

// SubscribeAgents opens an agents subscription and returns the current state with it (one encoded
// update per agent and run), atomically with respect to the updates that follow.
func (h *Hub) SubscribeAgents(ctx context.Context, id string) (*AgentSubscription, [][]byte) {
	h.mu.Lock()
	w := h.watchLocked(id)
	w.lastTouch = time.Now() // the loop cannot forget the watch while it starts
	h.mu.Unlock()
	tracked := h.ensureAgents(ctx, w)
	w.initMu.Lock()
	retry := !tracked && !w.none && h.opts.Agents != nil
	w.initMu.Unlock()
	// Registered after the first poll, with the state under the same lock: the client gets each update
	// once, in the state or on the channel.
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := &AgentSubscription{ch: make(chan []byte, subscriberQueue), h: h, w: w}
	w.subs[sub] = struct{}{}
	if retry && !w.polling {
		// No tracker yet (the session is not found yet, or finding it failed): the loop asks again
		// every Retry while this client stays, and polls once there is one.
		h.startLoopLocked(w)
	}
	snap := make([][]byte, 0, len(w.order))
	for _, k := range w.order {
		snap = append(snap, w.sent[k])
	}
	return sub, snap
}

// Agents returns a session's agents and workflow runs, polling them first when nobody watches, and
// keeps them followed for the grace period. ok is false when the session's provider has none.
func (h *Hub) Agents(ctx context.Context, id string) (agents []event.Agent, workflows []event.Workflow, ok bool) {
	h.mu.Lock()
	w := h.watchLocked(id)
	w.lastTouch = time.Now()
	h.mu.Unlock()
	if !h.ensureAgents(ctx, w) {
		h.mu.Lock()
		if len(w.subs) == 0 && !w.polling && h.watches[id] == w {
			delete(h.watches, id) // no tracker: nothing to keep
		}
		h.mu.Unlock()
		return nil, nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]event.Agent(nil), w.agents...), append([]event.Workflow(nil), w.workflows...), true
}

// ensureAgents creates the tracker and starts its loop, polling once first when the loop was not
// running, so the caller reads a fresh state. It reports whether the session has a tracker.
func (h *Hub) ensureAgents(ctx context.Context, w *agentWatch) bool {
	w.initMu.Lock()
	h.tryTrackerLocked(ctx, w)
	if w.tracker != nil {
		h.mu.Lock()
		running := w.polling
		h.mu.Unlock()
		if !running {
			h.pollAgents(ctx, w)
		}
	}
	t := w.tracker
	w.initMu.Unlock()
	if t == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	w.lastTouch = time.Now()
	if !w.polling {
		h.startLoopLocked(w)
	}
	return true
}

// tryTrackerLocked asks for the session's tracker, at most once per Retry. Callers hold w.initMu.
func (h *Hub) tryTrackerLocked(ctx context.Context, w *agentWatch) {
	if w.tracker != nil || w.none || h.opts.Agents == nil || time.Since(w.lastRetry) < h.opts.Retry {
		return
	}
	w.lastRetry = time.Now()
	t, ok, err := h.opts.Agents(ctx, w.id)
	switch {
	case errors.Is(err, provider.ErrNotFound): // not listed yet: asked again
	case err != nil:
		h.opts.Log.Warn("track agents", "session", w.id, "err", err)
	case ok:
		w.tracker = t
	default:
		w.none = true
	}
}

// startLoopLocked starts the polling loop. Callers hold h.mu.
func (h *Hub) startLoopLocked(w *agentWatch) {
	loopCtx, cancel := context.WithCancel(context.Background())
	w.polling, w.stop = true, cancel
	go h.agentsLoop(loopCtx, w)
}

// pollAgents polls the tracker and sends what changed. Callers hold w.initMu.
func (h *Hub) pollAgents(ctx context.Context, w *agentWatch) {
	agents, workflows, err := w.tracker.Poll(ctx)
	if err != nil {
		h.opts.Log.Warn("poll agents", "session", w.id, "err", err)
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	w.agents, w.workflows = agents, workflows
	order := make([]string, 0, len(agents)+len(workflows))
	update := func(key string, m event.Message) {
		order = append(order, key)
		data, err := event.Encode(m, 0)
		if err != nil {
			h.opts.Log.Error("encode message", "session", w.id, "type", m.Type(), "err", err)
			return
		}
		if bytes.Equal(w.sent[key], data) {
			return
		}
		w.sent[key] = data
		for sub := range w.subs {
			select {
			case sub.ch <- data:
			default:
				h.dropAgentsLocked(sub)
			}
		}
	}
	// Runs first: a client learns a run before the agents that point to it.
	for _, wf := range workflows {
		update("w"+wf.RunID, event.WorkflowUpdate{SessionID: w.id, Workflow: wf})
	}
	for _, ag := range agents {
		update("a"+ag.ID, event.AgentUpdate{SessionID: w.id, Agent: ag})
	}
	keep := make(map[string][]byte, len(order))
	for _, k := range order {
		if d, ok := w.sent[k]; ok {
			keep[k] = d
		}
	}
	w.sent, w.order = keep, order
}

// agentsLoop polls until nobody has watched the agents for the grace period, then forgets them.
func (h *Hub) agentsLoop(ctx context.Context, w *agentWatch) {
	t := time.NewTicker(h.opts.AgentPoll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.mu.Lock()
		idle := len(w.subs) == 0 && time.Since(w.lastTouch) > h.opts.Grace
		if idle {
			w.polling = false
			w.stop()
			if h.watches[w.id] == w {
				delete(h.watches, w.id)
			}
		}
		h.mu.Unlock()
		if idle {
			return
		}
		w.initMu.Lock()
		h.tryTrackerLocked(ctx, w)
		if w.tracker != nil {
			h.pollAgents(ctx, w)
		}
		w.initMu.Unlock()
	}
}

// WatchedAgents lists the sessions whose agents are polled (for /metrics and tests).
func (h *Hub) WatchedAgents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for id, w := range h.watches {
		if w.polling {
			out = append(out, id)
		}
	}
	return out
}
