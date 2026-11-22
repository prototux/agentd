package api

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/hub"
	"net.prototux/agentd/internal/provider"
)

// agentFake is the claude fake with one subagent "a1" in session "live".
type agentFake struct {
	*fake
	tracker *staticTracker
}

type staticTracker struct{ agents []event.Agent }

func (s *staticTracker) Poll(context.Context) ([]event.Agent, []event.Workflow, error) {
	return s.agents, []event.Workflow{{RunID: "wf1", Status: "running", Phases: []event.WorkflowPhase{}, AgentsTotal: 1}}, nil
}

func (f *agentFake) TrackAgents(context.Context, string) (provider.AgentTracker, error) {
	return f.tracker, nil
}
func (f *agentFake) HasAgent(_ context.Context, id, agentID string) bool {
	return id == "live" && agentID == "a1"
}
func (f *agentFake) FollowAgent(_ context.Context, id, agentID string) (provider.Follower, error) {
	if !f.HasAgent(context.Background(), id, agentID) {
		return nil, provider.ErrAgentNotFound
	}
	return &agentTranscript{}, nil
}

type agentTranscript struct{ done bool }

func (a *agentTranscript) Poll(context.Context) ([]event.Message, error) {
	if a.done {
		return nil, nil
	}
	a.done = true
	return []event.Message{event.UserPrompt{Text: "agent task"}, event.Status{State: event.StateBusy}, event.ToolStart{Name: "Bash", ToolID: "t1"}}, nil
}

func agentsServer(t *testing.T) (*httptest.Server, *hub.Hub) {
	t.Helper()
	reg := provider.NewRegistry()
	af := &agentFake{
		fake: &fake{name: "claude", sessions: []provider.Session{
			{ID: "live", Provider: "claude", Updated: now, Status: "busy", Liveness: provider.Terminal, Drive: provider.Drive{Prompt: provider.DriveNone}},
		}},
		tracker: &staticTracker{agents: []event.Agent{{ID: "a1", Kind: event.KindWorkflow, RunID: "wf1", Label: "build", State: event.AgentRunning}}},
	}
	reg.Register(af)
	reg.Register(&fake{name: "pi", sessions: []provider.Session{{ID: "p1", Provider: "pi", Liveness: provider.Ended}}})
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if sid, aid, ok := hub.SplitAgentKey(id); ok {
			f, err := af.FollowAgent(ctx, sid, aid)
			return f, err == nil, nil
		}
		a, _, err := reg.Find(ctx, "", id)
		if err != nil {
			return nil, false, nil
		}
		f, err := a.Follow(ctx, id)
		return f, true, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, AgentPoll: 10 * time.Millisecond,
		Agents: func(ctx context.Context, id string) (provider.AgentTracker, bool, error) {
			if id != "live" {
				return nil, false, nil
			}
			t, err := af.TrackAgents(ctx, id)
			return t, true, err
		}})
	s := &Server{Token: token, Registry: reg, Hub: h, Version: "test", DefaultProvider: "claude", Heartbeat: time.Hour}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); h.Close() })
	return ts, h
}

func TestAgentsRoute(t *testing.T) {
	ts, _ := agentsServer(t)
	expect(t, ts, "GET", "/api/sessions/live/agents", "", 200,
		`{"agents":[{"id":"a1","kind":"workflow","runId":"wf1","label":"build","state":"running","toolCount":0}],"provider":"claude","sessionId":"live","workflows":[{"runId":"wf1","phases":[],"agentsDone":0,"agentsFailed":0,"agentsTotal":1,"status":"running"}]}`)
	// pi has no subagents: empty lists, not an error.
	expect(t, ts, "GET", "/api/sessions/p1/agents", "", 200, `{"agents":[],"provider":"pi","sessionId":"p1","workflows":[]}`)
	expect(t, ts, "GET", "/api/sessions/nope/agents", "", 404, `{"error":"Session not found"}`)
}

func TestAgentTranscriptIsReadOnly(t *testing.T) {
	ts, _ := agentsServer(t)
	code, b := do(t, ts, "GET", "/api/messages?sessionId=live&agentId=a1", "", true)
	if code != 200 || !strings.HasPrefix(b, `{"messages":[{"id":1,"type":"user_prompt","text":"agent task"},{"id":2,"type":"status","state":"busy"},{"id":3,"type":"tool_start"`) ||
		!strings.Contains(b, `"agentId":"a1"`) || !strings.Contains(b, `"state":"busy"`) || !strings.Contains(b, `"sessionId":"live"`) {
		t.Fatalf("%d %s", code, b)
	}
	// The session's own messages are not the agent's.
	if _, b := do(t, ts, "GET", "/api/messages?sessionId=live", "", true); strings.Contains(b, "agent task") {
		t.Fatal(b)
	}
	expect(t, ts, "GET", "/api/messages?sessionId=live&agentId=zz", "", 404, `{"error":"Agent not found"}`)
	expect(t, ts, "GET", "/api/events?sessionId=live&agentId=zz", "", 404, `{"error":"Agent not found"}`)
	expect(t, ts, "GET", "/api/events?sessionId=live&agentId=..%2Fx", "", 404, `{"error":"Agent not found"}`)
	expect(t, ts, "POST", "/api/prompt", `{"sessionId":"live","agentId":"a1","text":"hi"}`, 400, `{"error":"`+errReadOnlyAgent+`"}`)
	expect(t, ts, "POST", "/api/interrupt", `{"sessionId":"live","agentId":"a1"}`, 400, `{"error":"`+errReadOnlyAgent+`"}`)

	r, closeFn := sse(t, ts, "sessionId=live&agentId=a1&needReplay=true")
	defer closeFn()
	readFrame(t, r)
	if f := readFrame(t, r); f != "id: 1\ndata: {\"type\":\"user_prompt\",\"text\":\"agent task\"}\n" {
		t.Fatalf("agent replay %q", f)
	}
}

func TestEventsAgentsOptIn(t *testing.T) {
	ts, h := agentsServer(t)
	// Without agents=1: session messages only.
	r, close1 := sse(t, ts, "sessionId=live&needReplay=true")
	defer close1()
	for range 4 { // :ok and the three backlog messages
		if f := readFrame(t, r); strings.Contains(f, "agent_update") || strings.Contains(f, "workflow_update") {
			t.Fatalf("agent update without agents=1: %q", f)
		}
	}
	// With agents=1: the replay, then the current agent state with an empty id field.
	r2, close2 := sse(t, ts, "sessionId=live&needReplay=true&agents=1")
	defer close2()
	var frames []string
	for range 6 {
		frames = append(frames, readFrame(t, r2))
	}
	if !strings.HasPrefix(frames[1], "id: 1\n") || frames[4] != "id:\ndata: {\"type\":\"workflow_update\",\"sessionId\":\"live\",\"workflow\":{\"runId\":\"wf1\",\"phases\":[],\"agentsDone\":0,\"agentsFailed\":0,\"agentsTotal\":1,\"status\":\"running\"}}\n" ||
		!strings.HasPrefix(frames[5], "id:\ndata: {\"type\":\"agent_update\",\"sessionId\":\"live\",\"agent\":{\"id\":\"a1\"") {
		t.Fatalf("%q", frames)
	}
	// Session messages keep their ids.
	h.Publish("live", event.TextDelta{Text: "next"})
	if f := readFrame(t, r2); !strings.HasPrefix(f, "id: 4\n") {
		t.Fatalf("%q", f)
	}
	if f := readFrame(t, r); !strings.HasPrefix(f, "id: 4\n") {
		t.Fatalf("%q", f)
	}
}
