package hub

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

type fakeTracker struct {
	mu     sync.Mutex
	agents []event.Agent
	runs   []event.Workflow
	polls  int
}

func (f *fakeTracker) Poll(context.Context) ([]event.Agent, []event.Workflow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	return append([]event.Agent(nil), f.agents...), append([]event.Workflow(nil), f.runs...), nil
}

func (f *fakeTracker) set(i int, state, action string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents[i].State, f.agents[i].LastAction = state, action
}

func agentsHub(ft *fakeTracker, follow FollowerFunc) *Hub {
	return New(follow, Options{
		PollInterval: 5 * time.Millisecond, AgentPoll: 5 * time.Millisecond, Grace: 30 * time.Millisecond,
		Agents: func(_ context.Context, id string) (provider.AgentTracker, bool, error) { return ft, id == "s", nil },
	})
}

func recv(t *testing.T, c <-chan []byte) string {
	t.Helper()
	select {
	case b := <-c:
		return string(b)
	case <-time.After(2 * time.Second):
		t.Fatal("no agent update")
	}
	return ""
}

func TestAgentUpdatesStayOutOfTheBuffer(t *testing.T) {
	ft := &fakeTracker{
		agents: []event.Agent{{ID: "a1", Kind: event.KindWorkflow, RunID: "wf1", State: event.AgentRunning, LastAction: "Bash: ls"}},
		runs:   []event.Workflow{{RunID: "wf1", Status: "running", AgentsTotal: 1}},
	}
	h := agentsHub(ft, nil)
	defer h.Close()
	sub, state := h.SubscribeAgents(context.Background(), "s")
	// The current state at once, runs first.
	if len(state) != 2 || !strings.HasPrefix(string(state[0]), `{"type":"workflow_update","sessionId":"s"`) ||
		!strings.HasPrefix(string(state[1]), `{"type":"agent_update","sessionId":"s","agent":{"id":"a1"`) {
		t.Fatalf("state %q", state)
	}
	// A change is sent once; an unchanged agent is not sent again.
	ft.set(0, event.AgentDone, "done")
	if got := recv(t, sub.C()); !strings.Contains(got, `"state":"done"`) {
		t.Fatal(got)
	}
	select {
	case b := <-sub.C():
		t.Fatalf("unchanged agent sent again: %s", b)
	case <-time.After(30 * time.Millisecond):
	}
	// Session messages and their ids know nothing of it.
	if got := h.After("s", 0); len(got) != 0 {
		t.Fatalf("agent updates in the buffer: %+v", got)
	}
	// A second client gets the state as it is now.
	sub2, state2 := h.SubscribeAgents(context.Background(), "s")
	if !strings.Contains(string(state2[1]), `"state":"done"`) {
		t.Fatalf("%s", state2[1])
	}
	ag, wf, ok := h.Agents(context.Background(), "s")
	if !ok || len(ag) != 1 || len(wf) != 1 || ag[0].State != event.AgentDone {
		t.Fatalf("%v %+v %+v", ok, ag, wf)
	}
	// Nobody watches: polling stops after the grace period and the state is forgotten.
	sub.Close()
	sub2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for len(h.WatchedAgents()) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	h.mu.Lock()
	n := len(h.watches)
	h.mu.Unlock()
	if len(h.WatchedAgents()) > 0 || n != 0 {
		t.Fatalf("still watched: %v (%d)", h.WatchedAgents(), n)
	}
	// A session without agents answers ok=false and leaves nothing behind.
	if _, _, ok := h.Agents(context.Background(), "other"); ok {
		t.Fatal("agents of a session without a tracker")
	}
	h.mu.Lock()
	n = len(h.watches)
	h.mu.Unlock()
	if n != 0 {
		t.Fatal("watch kept for a session without agents")
	}
	sub3, state3 := h.SubscribeAgents(context.Background(), "other")
	sub3.Close()
	h.mu.Lock()
	n = len(h.watches)
	h.mu.Unlock()
	if len(state3) != 0 || n != 0 {
		t.Fatal("watch kept after an agents=1 client of a session without agents")
	}
}

// An agent's transcript stream is a session of its own, forgotten with its buffer after the grace
// period; following it again rebuilds the same ids.
func TestAgentStreamIsForgottenAfterGrace(t *testing.T) {
	key := AgentKey("s", "a1")
	if sid, aid, ok := SplitAgentKey(key); !ok || sid != "s" || aid != "a1" {
		t.Fatal(sid, aid)
	}
	created := 0
	h := agentsHub(&fakeTracker{}, func(_ context.Context, id string) (provider.Follower, bool, error) {
		created++
		return &fakeFollower{}, id == key, nil
	})
	defer h.Close()
	sub, backlog := h.Subscribe(context.Background(), key)
	if len(backlog) != 1 || backlog[0].ID != 1 {
		t.Fatalf("%+v", backlog)
	}
	sub.Close()
	deadline := time.Now().Add(2 * time.Second)
	for h.Following(key) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.After(key, 0) != nil {
		t.Fatal("agent buffer kept after grace")
	}
	sub, backlog = h.Subscribe(context.Background(), key)
	defer sub.Close()
	if len(backlog) != 1 || backlog[0].ID != 1 || created != 2 {
		t.Fatalf("rebuilt %+v, followers %d", backlog, created)
	}
}

// A client that subscribes before the session can be found (not listed yet) still gets its agents:
// the loop asks for the tracker again while the client stays. A provider without trackers is not
// asked again.
func TestAgentsSubscriptionRetriesAnUnknownSession(t *testing.T) {
	ft := &fakeTracker{agents: []event.Agent{{ID: "a1", State: event.AgentRunning}}}
	var mu sync.Mutex
	calls := map[string]int{}
	h := New(nil, Options{
		AgentPoll: 5 * time.Millisecond, Grace: 30 * time.Millisecond, Retry: 10 * time.Millisecond,
		Agents: func(_ context.Context, id string) (provider.AgentTracker, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			calls[id]++
			switch {
			case id == "pi":
				return nil, false, nil
			case calls[id] < 3:
				return nil, false, provider.ErrNotFound
			}
			return ft, true, nil
		},
	})
	defer h.Close()
	sub, state := h.SubscribeAgents(context.Background(), "s")
	defer sub.Close()
	if len(state) != 0 {
		t.Fatalf("state before the session is found: %q", state)
	}
	if got := recv(t, sub.C()); !strings.Contains(got, `"id":"a1"`) {
		t.Fatalf("update after the retry: %s", got)
	}

	pi, _ := h.SubscribeAgents(context.Background(), "pi")
	defer pi.Close()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if calls["pi"] != 1 {
		t.Fatalf("a provider without trackers asked %d times", calls["pi"])
	}
}
