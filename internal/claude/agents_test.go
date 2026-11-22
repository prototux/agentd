package claude

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
)

const (
	subagentID = "a0000000000000001" // Agent tool subagent, finished
	doneRun    = "wf_fixture-done"   // finished run with its summary file
	liveRun    = "wf_fixture-live"   // running run, no summary yet
	liveDone   = "a0000000000000004" // of liveRun, has its journal result
	liveBusy   = "a0000000000000005" // of liveRun, ends on a tool call
)

// agentsHome is home() with the S11 fixture session directory under the TUI session.
func agentsHome(t *testing.T) (*Adapter, string) {
	t.Helper()
	a, claudeHome := home(t, "busy")
	dir := filepath.Join(claudeHome, "projects", ProjectDir("/work/spike/ws"), tuiID)
	os.RemoveAll(dir)
	src := fixture("agents/session")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dir, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, rel), b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, dir
}

func pollAgents(t *testing.T, a *Adapter) (map[string]event.Agent, map[string]event.Workflow) {
	t.Helper()
	tr, err := a.TrackAgents(context.Background(), tuiID)
	if err != nil {
		t.Fatal(err)
	}
	return pollTracker(t, tr.(*agentTracker))
}

func pollTracker(t *testing.T, tr *agentTracker) (map[string]event.Agent, map[string]event.Workflow) {
	t.Helper()
	agents, runs, err := tr.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	am, wm := map[string]event.Agent{}, map[string]event.Workflow{}
	for _, ag := range agents {
		am[ag.ID] = ag
	}
	for _, w := range runs {
		wm[w.RunID] = w
	}
	return am, wm
}

func TestAgentsFromFixture(t *testing.T) {
	a, _ := agentsHome(t)
	agents, runs := pollAgents(t, a)
	if len(agents) != 5 || len(runs) != 2 {
		t.Fatalf("%d agents, %d runs: %+v %+v", len(agents), len(runs), agents, runs)
	}

	sub := agents[subagentID]
	if sub.Kind != event.KindSubagent || sub.State != event.AgentDone || sub.Label != "Look up hooks" ||
		sub.AgentType != "general-purpose" || sub.ToolUseID != "toolu_fixture000000000000001" || sub.ToolCount != 5 ||
		sub.RunID != "" || sub.EndedAt == "" || sub.StartedAt == "" || sub.Tokens == nil || *sub.Tokens <= 0 ||
		!strings.HasPrefix(sub.Model, "claude-") || !strings.HasPrefix(sub.LastAction, "Anonymised text") {
		t.Fatalf("subagent %+v", sub)
	}

	// A finished run: the summary file's counts win over what the transcripts show.
	build := agents["a0000000000000002"]
	if build.Kind != event.KindWorkflow || build.RunID != doneRun || build.State != event.AgentDone ||
		build.Label != "build step" || build.Phase != "Build" || build.ToolCount != 40 || build.Tokens == nil ||
		*build.Tokens != 1000 || build.EndedAt == "" || build.LastAction != "Anonymised summary" {
		t.Fatalf("done run agent %+v", build)
	}
	done := runs[doneRun]
	if done.Name != "fixture-done" || done.Status != "completed" || done.AgentsDone != 2 || done.AgentsTotal != 2 ||
		len(done.Phases) != 2 || done.CurrentPhase != "Review" || done.Tokens == nil || *done.Tokens != 3000 ||
		done.ToolCalls == nil || *done.ToolCalls != 81 || done.EndedAt == "" || done.Summary == "" {
		t.Fatalf("done run %+v", done)
	}

	// A running run: the journal says who ended, the script file names the run.
	if ag := agents[liveDone]; ag.State != event.AgentDone || ag.ToolCount != 2 || ag.Phase != "Build" {
		t.Fatalf("live run, done agent %+v", ag)
	}
	busy := agents[liveBusy]
	if busy.State != event.AgentRunning || busy.ToolCount != 15 || busy.EndedAt != "" ||
		!strings.HasPrefix(busy.LastAction, "Bash: echo anonymised-") || busy.Label != "live review" {
		t.Fatalf("live run, busy agent %+v", busy)
	}
	live := runs[liveRun]
	if live.Name != "fixture-live" || live.Status != "running" || live.AgentsDone != 1 || live.AgentsTotal != 2 ||
		live.CurrentPhase != "Review" || live.Tokens != nil || len(live.Phases) != 0 {
		t.Fatalf("live run %+v", live)
	}
}

func TestAgentsFollowGrowingFiles(t *testing.T) {
	a, dir := agentsHome(t)
	tr, _ := a.TrackAgents(context.Background(), tuiID)
	pollTracker(t, tr.(*agentTracker))
	wl := filepath.Join(dir, "subagents", "workflows", liveRun)
	path := filepath.Join(wl, "agent-"+liveBusy+".jsonl")
	appendTo := func(p, s string) {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(s)
		f.Close()
	}
	rec := `{"isSidechain":true,"type":"assistant","timestamp":"2026-11-22T16:10:00.000Z","message":{"role":"assistant","id":"msg_new","model":"claude-opus-5-5","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_new","name":"Read","input":{"file_path":"/work/spike/ws/new.go"}}]}}`
	// Half a line is not a record yet.
	appendTo(path, rec[:40])
	if ag, _ := pollTracker(t, tr.(*agentTracker)); ag[liveBusy].ToolCount != 15 {
		t.Fatalf("partial line counted: %+v", ag[liveBusy])
	}
	appendTo(path, rec[40:]+"\n")
	ag, _ := pollTracker(t, tr.(*agentTracker))
	if b := ag[liveBusy]; b.ToolCount != 16 || b.LastAction != "Read: /work/spike/ws/new.go" || b.State != event.AgentRunning {
		t.Fatalf("after append: %+v", b)
	}
	// The journal's result ends it; a third agent starts before its transcript exists.
	appendTo(filepath.Join(wl, "journal.jsonl"), `{"type":"result","agentId":"`+liveBusy+`","result":{}}`+"\n"+
		`{"type":"started","agentId":"a0000000000000006","label":"fix","phase":"Fix"}`+"\n")
	ag, runs := pollTracker(t, tr.(*agentTracker))
	if ag[liveBusy].State != event.AgentDone || ag[liveBusy].EndedAt == "" {
		t.Fatalf("after result: %+v", ag[liveBusy])
	}
	if n := ag["a0000000000000006"]; n.State != event.AgentRunning || n.Label != "fix" || n.Phase != "Fix" || n.RunID != liveRun {
		t.Fatalf("journal-only agent %+v", n)
	}
	if w := runs[liveRun]; w.AgentsDone != 2 || w.AgentsTotal != 3 || w.CurrentPhase != "Fix" {
		t.Fatalf("run %+v", w)
	}
	// The summary file arrives late and is read when it appears.
	os.WriteFile(filepath.Join(dir, "workflows", liveRun+".json"), []byte(`{"workflowName":"named-late","status":"failed","agentCount":3,"phases":[{"title":"Build"}]}`), 0o600)
	ag, runs = pollTracker(t, tr.(*agentTracker))
	if w := runs[liveRun]; w.Name != "named-late" || w.Status != "failed" || len(w.Phases) != 1 {
		t.Fatalf("late summary %+v", w)
	}
	if n := ag["a0000000000000006"]; n.State != event.AgentFailed {
		t.Fatalf("agent of a failed run without a result: %+v", n)
	}
}

func TestAgentsOfEndedSessionGoStale(t *testing.T) {
	a, dir := agentsHome(t)
	// No process for the session any more (its registry entry is gone), and nothing written for an hour.
	os.Remove(filepath.Join(a.opts.Home, "sessions", strconv.Itoa(tuiPID)+".json"))
	old := time.Now().Add(-2 * staleAfter)
	wl := filepath.Join(dir, "subagents", "workflows", liveRun)
	for _, p := range []string{filepath.Join(wl, "agent-"+liveBusy+".jsonl"), filepath.Join(wl, "journal.jsonl"), wl} {
		os.Chtimes(p, old, old) // the run's own writes count too
	}
	agents, runs := pollAgents(t, a)
	if agents[liveBusy].State != event.AgentFailed || runs[liveRun].Status != "interrupted" || runs[liveRun].AgentsFailed != 1 {
		t.Fatalf("stale: %+v %+v", agents[liveBusy], runs[liveRun])
	}
	if runs[doneRun].Status != "completed" {
		t.Fatalf("a finished run keeps its status: %+v", runs[doneRun])
	}
}

func TestFollowAgentTranscript(t *testing.T) {
	a, _ := agentsHome(t)
	ctx := context.Background()
	if _, err := a.FollowAgent(ctx, tuiID, "a0000000000000099"); err == nil {
		t.Fatal("unknown agent followed")
	}
	if a.HasAgent(ctx, tuiID, "../x") || !a.HasAgent(ctx, tuiID, liveBusy) {
		t.Fatal("HasAgent")
	}
	for _, c := range []struct {
		id    string
		ended bool
	}{{subagentID, true}, {liveDone, true}, {liveBusy, false}} {
		f, err := a.FollowAgent(ctx, tuiID, c.id)
		if err != nil {
			t.Fatal(err)
		}
		first, _ := f.Poll(ctx)
		got := types(first)
		if !strings.HasPrefix(got, "user_prompt status:busy") || !strings.Contains(got, "tool_start tool_end") {
			t.Fatalf("%s: %s", c.id, got)
		}
		// The backlog of an agent that ended (final answer, or its journal result) closes its turn.
		if ended := strings.HasSuffix(got, "result status:idle"); ended != c.ended {
			t.Fatalf("%s backlog: %s", c.id, got)
		}
		if second, _ := f.Poll(ctx); len(second) != 0 {
			t.Fatalf("%s second poll: %s", c.id, types(second))
		}
	}
	// A live agent's final answer closes the turn at the next quiet poll, not while records still come.
	a2, dir := agentsHome(t)
	path := filepath.Join(dir, "subagents", "workflows", liveRun, "agent-"+liveBusy+".jsonl")
	f, _ := a2.FollowAgent(ctx, tuiID, liveBusy)
	f.Poll(ctx)
	fa, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	fa.WriteString(`{"isSidechain":true,"type":"user","timestamp":"2026-11-22T16:10:00.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":"ok"}]}}` + "\n" +
		`{"isSidechain":true,"type":"assistant","timestamp":"2026-11-22T16:10:01.000Z","message":{"role":"assistant","id":"m9","stop_reason":"end_turn","content":[{"type":"text","text":"All done."}]}}` + "\n")
	fa.Close()
	if got := types(must(f.Poll(ctx))); got != "tool_end text_delta" {
		t.Fatalf("live final answer: %s", got)
	}
	if got := types(must(f.Poll(ctx))); got != "result status:idle" {
		t.Fatalf("quiet poll after the final answer: %s", got)
	}
}

func TestAgentLabels(t *testing.T) {
	a, _ := agentsHome(t)
	if l := a.AgentLabel(tuiID, liveBusy); l != "live review" {
		t.Fatal(l)
	}
	if id, l := a.agentForToolUse(tuiID, "toolu_fixture000000000000001"); id != subagentID || l != "Look up hooks" {
		t.Fatal(id, l)
	}
	if id, _ := a.agentForToolUse(tuiID, "toolu_other"); id != "" {
		t.Fatal(id)
	}
}

// A hosted process's permission request from a subagent names it: by Claude Code's agent_id, or by
// the parent tool call its tool call was streamed under.
func TestHostedRequestNamesSubagent(t *testing.T) {
	a, _ := agentsHome(t)
	h := &hosted{a: a, id: tuiID}
	parent := "toolu_fixture000000000000001"
	h.subagentTools([]byte(`{"type":"assistant","parent_tool_use_id":"`+parent+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_sub1","name":"Bash","input":{}}]}}`), parent)
	if id, l := h.requestAgent(canUseTool{ToolUseID: "toolu_sub1"}); id != subagentID || l != "Look up hooks" {
		t.Fatal(id, l)
	}
	if id, l := h.requestAgent(canUseTool{ToolUseID: "toolu_main"}); id != "" || l != "" {
		t.Fatal(id, l)
	}
	if id, l := h.requestAgent(canUseTool{AgentID: liveBusy, ToolUseID: "toolu_x"}); id != liveBusy || l != "live review" {
		t.Fatal(id, l)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func appendLines(t *testing.T, p string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
}

func notification(kind, at, taskID, status string) string {
	text := `<task-notification>\n<task-id>` + taskID + `</task-id>\n<status>` + status + `</status>\n<summary>Agent \"x\" stopped</summary>\n</task-notification>`
	if kind == "queue-operation" {
		return `{"type":"queue-operation","operation":"enqueue","timestamp":"` + at + `","content":"` + text + `"}`
	}
	return `{"type":"user","timestamp":"` + at + `","message":{"role":"user","content":"` + text + `"}}`
}

// An Agent tool subagent stopped inside a terminal that stays open never writes a final answer: the
// parent's task notification ends it, and a later write (the agent resumed) makes it run again.
func TestSubagentEndsAtParentNotification(t *testing.T) {
	a, dir := agentsHome(t)
	parent := dir + ".jsonl"
	agent := filepath.Join(dir, "subagents", "agent-"+subagentID+".jsonl")
	tool := func(at string) string {
		return `{"isSidechain":true,"type":"assistant","timestamp":"` + at + `","message":{"role":"assistant","id":"m` + at[17:19] + `","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_x","name":"Bash","input":{"command":"make"}}]}}`
	}
	appendLines(t, agent, tool("2026-11-22T15:30:00.000Z"))
	tr, _ := a.TrackAgents(context.Background(), tuiID)
	poll := func() event.Agent { ag, _ := pollTracker(t, tr.(*agentTracker)); return ag[subagentID] }
	if ag := poll(); ag.State != event.AgentRunning {
		t.Fatalf("on a tool call: %+v", ag)
	}
	// The same text quoted in a tool result (a transcript read by a tool) is no notification.
	appendLines(t, parent, `{"type":"user","timestamp":"2026-11-22T15:31:00.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"<task-notification>\n<task-id>`+subagentID+`</task-id>\n<status>killed</status>"}]}}`)
	if ag := poll(); ag.State != event.AgentRunning {
		t.Fatalf("quoted notification ended it: %+v", ag)
	}
	appendLines(t, parent, notification("queue-operation", "2026-11-22T15:31:05.000Z", subagentID, "killed"))
	if ag := poll(); ag.State != event.AgentFailed || ag.EndedAt != "2026-11-22T15:31:05.000Z" {
		t.Fatalf("killed: %+v", ag)
	}
	appendLines(t, agent, tool("2026-11-22T15:32:00.000Z"))
	if ag := poll(); ag.State != event.AgentRunning {
		t.Fatalf("resumed after its notification: %+v", ag)
	}
	appendLines(t, parent, notification("user", "2026-11-22T15:33:00.000Z", subagentID, "completed"))
	if ag := poll(); ag.State != event.AgentDone {
		t.Fatalf("completed: %+v", ag)
	}
}

// With the session's process still there, an agent that wrote nothing for staleLiveAfter is ended too,
// and a journal-only agent (no transcript yet) or an empty run goes stale by the journal's last write.
func TestAgentsGoStaleWithLiveParentAndWithoutTranscript(t *testing.T) {
	a, dir := agentsHome(t)
	wl := filepath.Join(dir, "subagents", "workflows", liveRun)
	busy := filepath.Join(wl, "agent-"+liveBusy+".jsonl")
	set := func(p string, ago time.Duration) {
		at := time.Now().Add(-ago)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	set(busy, time.Hour)
	if ag, _ := pollAgents(t, a); ag[liveBusy].State != event.AgentRunning {
		t.Fatalf("1 h quiet, live session: %+v", ag[liveBusy])
	}
	set(busy, staleLiveAfter+time.Minute)
	set(filepath.Join(wl, "journal.jsonl"), staleLiveAfter+time.Minute)
	set(wl, staleLiveAfter+time.Minute)
	if ag, runs := pollAgents(t, a); ag[liveBusy].State != event.AgentFailed || runs[liveRun].Status != "interrupted" {
		t.Fatalf("past the live bound: %+v %+v", ag[liveBusy], runs[liveRun])
	}

	// A journal-only agent and a run that only launched, in a session with no process.
	os.Remove(filepath.Join(a.opts.Home, "sessions", strconv.Itoa(tuiPID)+".json"))
	appendLines(t, filepath.Join(wl, "journal.jsonl"), `{"type":"started","key":"v2:live2","agentId":"a0000000000000006","label":"fix","phase":"Fix"}`)
	empty := filepath.Join(dir, "subagents", "workflows", "wf_fixture-empty")
	os.MkdirAll(empty, 0o755)
	appendLines(t, filepath.Join(empty, "journal.jsonl"), `{"type":"launched"}`)
	if ag, runs := pollAgents(t, a); ag["a0000000000000006"].State != event.AgentRunning || runs["wf_fixture-empty"].Status != "running" {
		t.Fatalf("just written: %+v %+v", ag["a0000000000000006"], runs["wf_fixture-empty"])
	}
	set(filepath.Join(wl, "journal.jsonl"), 2*staleAfter)
	set(filepath.Join(empty, "journal.jsonl"), 2*staleAfter)
	set(empty, 2*staleAfter)
	if ag, runs := pollAgents(t, a); ag["a0000000000000006"].State != event.AgentFailed || runs["wf_fixture-empty"].Status != "interrupted" {
		t.Fatalf("stale journal: %+v %+v", ag["a0000000000000006"], runs["wf_fixture-empty"])
	}
}

// A retried agent call (same journal key, new agent id) replaces the earlier agent; once the summary
// lists the run's agents, an earlier attempt's agents are left out too (real runs show both).
func TestRetriedWorkflowAgentsAreLeftOut(t *testing.T) {
	a, dir := agentsHome(t)
	wl := filepath.Join(dir, "subagents", "workflows", liveRun)
	appendLines(t, filepath.Join(wl, "journal.jsonl"), `{"type":"started","key":"v2:live1","agentId":"a0000000000000007","label":"live review","phase":"Review"}`)
	ag, runs := pollAgents(t, a)
	if _, ok := ag[liveBusy]; ok || ag["a0000000000000007"].State != event.AgentRunning {
		t.Fatalf("retry: %+v", ag)
	}
	if w := runs[liveRun]; w.AgentsTotal != 2 || w.AgentsDone != 1 || w.AgentsFailed != 0 {
		t.Fatalf("retry counts: %+v", w)
	}
	// An earlier attempt's agent with another key, not in the finished run's summary.
	wd := filepath.Join(dir, "subagents", "workflows", doneRun)
	journal := filepath.Join(wd, "journal.jsonl")
	appendLines(t, journal, `{"type":"started","key":"v2:old","agentId":"a0000000000000008","label":"old","phase":"Build"}`)
	summary := filepath.Join(dir, "workflows", doneRun+".json")
	now := time.Now()
	os.Chtimes(journal, now.Add(-time.Minute), now.Add(-time.Minute))
	os.Chtimes(summary, now, now)
	ag, runs = pollAgents(t, a)
	if _, ok := ag["a0000000000000008"]; ok {
		t.Fatalf("earlier attempt's agent shown: %+v", ag["a0000000000000008"])
	}
	if w := runs[doneRun]; w.Status != "completed" || w.AgentsTotal != 2 || w.AgentsFailed != 0 {
		t.Fatalf("finished run: %+v", w)
	}
}

// A summary older than the journal is left from an earlier attempt of a resumed run: the run is running
// again, and its new agents are not failed by the old status.
func TestResumedRunIgnoresOldSummary(t *testing.T) {
	a, dir := agentsHome(t)
	summary := filepath.Join(dir, "workflows", liveRun+".json")
	os.WriteFile(summary, []byte(`{"workflowName":"named","status":"failed","agentCount":2,"startTime":1,"durationMs":5}`), 0o600)
	journal := filepath.Join(dir, "subagents", "workflows", liveRun, "journal.jsonl")
	now := time.Now()
	os.Chtimes(summary, now.Add(-time.Minute), now.Add(-time.Minute))
	os.Chtimes(journal, now, now)
	ag, runs := pollAgents(t, a)
	if w := runs[liveRun]; w.Status != "running" || w.EndedAt != "" || w.Name != "named" {
		t.Fatalf("resumed run: %+v", w)
	}
	if ag[liveBusy].State != event.AgentRunning {
		t.Fatalf("resumed run's agent: %+v", ag[liveBusy])
	}
	// The summary written again at the end counts.
	os.Chtimes(summary, now.Add(time.Second), now.Add(time.Second))
	if _, runs := pollAgents(t, a); runs[liveRun].Status != "failed" {
		t.Fatalf("new summary: %+v", runs[liveRun])
	}
}

// A run stopped before it wrote a summary ends at its Workflow call's task notification, which the
// launch result ties to the run.
func TestRunEndsAtItsTaskNotification(t *testing.T) {
	a, dir := agentsHome(t)
	parent := dir + ".jsonl"
	appendLines(t, parent, `{"type":"user","timestamp":"2026-11-22T16:00:00.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_wf","content":"Workflow launched in background."}]},"toolUseResult":{"status":"async_launched","taskId":"wtask0001","runId":"`+liveRun+`"}}`)
	if _, runs := pollAgents(t, a); runs[liveRun].Status != "running" {
		t.Fatalf("launched: %+v", runs[liveRun])
	}
	// The notification must be later than the journal's last write: use the present.
	at := time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano)
	appendLines(t, parent, notification("queue-operation", at, "wtask0001", "killed"))
	ag, runs := pollAgents(t, a)
	if w := runs[liveRun]; w.Status != "killed" || w.EndedAt == "" {
		t.Fatalf("killed run: %+v", w)
	}
	if ag[liveBusy].State != event.AgentFailed || ag[liveDone].State != event.AgentDone {
		t.Fatalf("agents of the killed run: %+v %+v", ag[liveBusy], ag[liveDone])
	}
}
