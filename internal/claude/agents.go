package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/provider"
)

// Subagents and workflow runs (S11). A session's directory (its transcript path without ".jsonl")
// holds them:
//
//	subagents/agent-<id>.jsonl + .meta.json                 Agent tool subagents
//	subagents/workflows/<runId>/journal.jsonl               started / result per workflow agent
//	subagents/workflows/<runId>/agent-<id>.jsonl + .meta.json
//	workflows/<runId>.json                                  the run's summary, written at the end
//	workflows/scripts/<name>-<runId>.js                     the run's script (its name before the summary)
//
// The tracker keeps a summary per agent (counts, the latest action), never the records, and reads each
// file incrementally, so a session with many large agents costs a few hundred bytes per agent.
const (
	maxAgents     = 256 // agents tracked per session, the most recently written ones
	maxRuns       = 64  // workflow runs tracked per session, likewise
	lastActionLen = 120
	// staleAfter: an unfinished agent of a session with no process that has written nothing for this
	// long was interrupted. Long tool calls (a 30 min build) stay under it.
	staleAfter = 45 * time.Minute
	// staleLiveAfter is the same bound while the session still has a process: an agent stopped in a
	// terminal that stays open writes nothing more and may get no notification. It is longer, as a live
	// agent may wait for the owner's permission answer without writing.
	staleLiveAfter = 2 * time.Hour
	maxNotes       = 4096 // task notifications remembered per session
)

type agentMeta struct {
	AgentType     string `json:"agentType"`
	Description   string `json:"description"`
	ToolUseID     string `json:"toolUseId"`
	Model         string `json:"model"`
	WorkflowPhase string `json:"workflowPhase"`
}

// agentScan is what the tracker keeps of one agent transcript.
type agentScan struct {
	id, runID, path string
	meta            agentMeta
	metaOK          bool
	tail            jsonl.Tailer
	mod             time.Time // file modification time
	sum             agentSummary
}

// agentSummary is folded from an agent transcript, one record at a time.
type agentSummary struct {
	started, updated time.Time
	lastAction       string
	tools            int
	tokens           int64
	hasTokens        bool
	model            string
	// finished: the latest record is a final answer (end_turn without a tool call).
	finished bool
}

func (s *agentSummary) feed(line []byte) {
	var r record
	if json.Unmarshal(line, &r) != nil {
		return
	}
	if t, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
		if s.started.IsZero() {
			s.started = t
		}
		s.updated = t
	}
	m := r.Message
	switch {
	case m == nil:
	case r.Type == "user" && !r.IsMeta:
		s.finished = false // a tool result, or a new message to a resumed agent
	case r.Type == "assistant":
		if m.Model != "" && !strings.HasPrefix(m.Model, "<") { // "<synthetic>" records are Claude Code's own
			s.model = m.Model
		}
		if u := m.Usage; u != nil {
			s.tokens, s.hasTokens = u.InputTokens+u.CacheCreationInputTokens+u.CacheReadInputTokens, true
		}
		tool := false
		for _, b := range m.blocks() {
			switch b.Type {
			case "tool_use":
				tool = true
				s.tools++
				input := map[string]any{}
				_ = json.Unmarshal(b.Input, &input)
				s.lastAction = b.Name
				if sum := event.Summarize(b.Name, input); sum != b.Name {
					s.lastAction += ": " + sum
				}
			case "text":
				if l := firstLine(b.Text); l != "" {
					s.lastAction = l
				}
			}
		}
		s.finished = !tool && (m.StopReason == "end_turn" || m.StopReason == "stop_sequence")
	}
	s.lastAction = event.Truncate(s.lastAction, lastActionLen)
}

func firstLine(s string) string {
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}

// journalRecord is one line of a workflow run's journal.jsonl.
type journalRecord struct {
	Type    string          `json:"type"`
	Key     string          `json:"key"` // the agent call's cache key: a retry starts it again
	AgentID string          `json:"agentId"`
	Label   string          `json:"label"`
	Phase   string          `json:"phase"`
	Error   json.RawMessage `json:"error"`
}

type journalAgent struct {
	label, phase string
	ended        bool
	failed       bool
	// superseded: a later "started" of the same key (a retry, or a resumed run) replaced this agent.
	superseded bool
}

// runFile is the part of workflows/<runId>.json agentd reads.
type runFile struct {
	WorkflowName   string                `json:"workflowName"`
	Summary        string                `json:"summary"`
	Status         string                `json:"status"`
	StartTime      int64                 `json:"startTime"`
	DurationMs     *int64                `json:"durationMs"`
	AgentCount     int                   `json:"agentCount"`
	TotalTokens    *int64                `json:"totalTokens"`
	TotalToolCalls *int                  `json:"totalToolCalls"`
	Phases         []event.WorkflowPhase `json:"phases"`
	Progress       []progressItem        `json:"workflowProgress"`
}

type progressItem struct {
	Type            string `json:"type"`
	Title           string `json:"title"`
	AgentID         string `json:"agentId"`
	Label           string `json:"label"`
	PhaseTitle      string `json:"phaseTitle"`
	Model           string `json:"model"`
	State           string `json:"state"`
	StartedAt       int64  `json:"startedAt"`
	DurationMs      int64  `json:"durationMs"`
	Tokens          *int64 `json:"tokens"`
	ToolCalls       *int   `json:"toolCalls"`
	LastToolSummary string `json:"lastToolSummary"`
}

// runScan is what the tracker keeps of one workflow run.
type runScan struct {
	id         string
	journal    jsonl.Tailer
	order      []string // agent ids in start order
	agents     map[string]*journalAgent
	byKey      map[string]string // agent id per journal key
	lastPhase  string
	journalMod time.Time
	mod        time.Time // the latest write seen in the run: its directory, journal or summary

	file      *runFile
	fileStamp [2]int64 // size and mtime of the parsed file
	progress  map[string]progressItem
	name      string // from the script file name, until the summary names the run
}

// summary is the run's summary file, unless the journal was written after it: then it is left from
// an earlier attempt of a run that was resumed, and says nothing of the attempt in progress. Claude
// Code writes the summary after the journal's last line.
func (r *runScan) summary() *runFile {
	if r.file == nil || r.journalMod.After(time.Unix(0, r.fileStamp[1])) {
		return nil
	}
	return r.file
}

// hidden reports whether an agent of the run is left out: replaced by a retry of its call, or, once
// the run's summary lists its agents, not one of them (an earlier attempt's).
func (r *runScan) hidden(id string) bool {
	if ja := r.agents[id]; ja != nil && ja.superseded {
		return true
	}
	if f := r.summary(); f != nil && len(r.progress) > 0 {
		_, listed := r.progress[id]
		return !listed
	}
	return false
}

type agentTracker struct {
	a  *Adapter
	id string

	mu     sync.Mutex
	agents map[string]*agentScan
	runs   map[string]*runScan
	parent parentScan
}

// parentScan reads the session's own transcript for what ends its agents from outside: Claude Code's
// task notifications (an agent or a workflow stopped: completed, failed, killed, stopped) and the
// Workflow tool's launch result, which gives the task id of a run. Only those lines are decoded.
type parentScan struct {
	tail    jsonl.Tailer
	notes   map[string]taskNote // by task id: an agent id, or a workflow's task id
	runTask map[string]string   // task id per run id
}

type taskNote struct {
	status string
	at     time.Time
}

var (
	notificationMark = []byte("<task-notification>")
	runIDMark        = []byte(`"runId"`)
)

func (p *parentScan) scan(path string) {
	if p.notes == nil {
		p.notes, p.runTask = map[string]taskNote{}, map[string]string{}
		p.tail.OnReset = func() { clear(p.notes); clear(p.runTask) }
	}
	p.tail.Path = path
	_, _ = p.tail.Each(p.feed)
}

func (p *parentScan) feed(line []byte) {
	notification, launch := bytes.Contains(line, notificationMark), bytes.Contains(line, runIDMark)
	if !notification && !launch {
		return
	}
	var r struct {
		record
		Content json.RawMessage `json:"content"` // a queue-operation's text
	}
	if json.Unmarshal(line, &r) != nil {
		return
	}
	if launch && r.Type == "user" && len(r.ToolUseResult) > 0 {
		var res struct {
			TaskID string `json:"taskId"`
			RunID  string `json:"runId"`
		}
		if json.Unmarshal(r.ToolUseResult, &res) == nil && res.TaskID != "" && res.RunID != "" && len(p.runTask) < maxNotes {
			p.runTask[res.RunID] = res.TaskID
		}
	}
	if !notification {
		return
	}
	// Only the notification itself: a record that starts with it. The same text quoted in a tool
	// result (a transcript read by a tool) is not one.
	var text string
	switch {
	case r.Type == "queue-operation":
		_ = json.Unmarshal(r.Content, &text)
	case r.Type == "user" && r.Message != nil:
		_ = json.Unmarshal(r.Message.Content, &text)
	}
	if !strings.HasPrefix(strings.TrimSpace(text), "<task-notification>") {
		return
	}
	at, _ := time.Parse(time.RFC3339Nano, r.Timestamp)
	id, status := tagText(text, "task-id"), tagText(text, "status")
	if id == "" || status == "" {
		return
	}
	if _, known := p.notes[id]; !known && len(p.notes) >= maxNotes {
		return
	}
	if old, ok := p.notes[id]; !ok || !at.Before(old.at) {
		p.notes[id] = taskNote{status: status, at: at}
	}
}

// tagText is the text of the first <tag>…</tag> in s.
func tagText(s, tag string) string {
	_, rest, ok := strings.Cut(s, "<"+tag+">")
	if !ok {
		return ""
	}
	v, _, ok := strings.Cut(rest, "</"+tag+">")
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

// note is the latest task notification of an agent or a run's task, if it came at or after since: an
// agent that wrote again after its notification was resumed.
func (p *parentScan) note(taskID string, since time.Time) (taskNote, bool) {
	n, ok := p.notes[taskID]
	if !ok || n.at.Before(since) {
		return taskNote{}, false
	}
	return n, true
}

func (a *Adapter) sessionDir(id string) (string, bool) {
	p, ok := a.path(id)
	if !ok {
		return "", false
	}
	return strings.TrimSuffix(p, ".jsonl"), true
}

// TrackAgents implements provider.AgentAdapter.
func (a *Adapter) TrackAgents(_ context.Context, id string) (provider.AgentTracker, error) {
	return &agentTracker{a: a, id: id, agents: map[string]*agentScan{}, runs: map[string]*runScan{}}, nil
}

// parentLive reports whether the session has a process (hosted or registered).
func (a *Adapter) parentLive(id string) bool {
	if a.IsHosted(id) {
		return true
	}
	_, live := a.reg.get(id)
	return live
}

type found struct {
	path, runID string
	mod         time.Time
}

// discover lists the agent transcripts and workflow runs of a session directory, newest first,
// capped at maxAgents and maxRuns.
func discover(dir string) (agents map[string]found, runs map[string]time.Time) {
	agents, runs = map[string]found{}, map[string]time.Time{}
	add := func(d, runID string) {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
			info, err := e.Info()
			if err != nil || !provider.ValidAgentID(id) {
				continue
			}
			agents[id] = found{path: filepath.Join(d, name), runID: runID, mod: info.ModTime()}
		}
	}
	add(filepath.Join(dir, "subagents"), "")
	wdir := filepath.Join(dir, "subagents", "workflows")
	entries, _ := os.ReadDir(wdir)
	for _, e := range entries {
		if !e.IsDir() || !provider.ValidID(e.Name()) {
			continue
		}
		info, _ := e.Info()
		runs[e.Name()] = modTime(info)
	}
	if files, _ := os.ReadDir(filepath.Join(dir, "workflows")); files != nil {
		for _, e := range files {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || e.IsDir() || !provider.ValidID(id) {
				continue
			}
			info, _ := e.Info()
			runs[id] = later(runs[id], modTime(info))
		}
	}
	runs = newest(runs, maxRuns, func(t time.Time) time.Time { return t })
	for id := range runs {
		add(filepath.Join(wdir, id), id)
	}
	agents = newest(agents, maxAgents, func(f found) time.Time { return f.mod })
	return agents, runs
}

func modTime(info fs.FileInfo) time.Time {
	if info == nil {
		return time.Time{}
	}
	return info.ModTime()
}

// newest keeps the n most recent entries of m.
func newest[V any](m map[string]V, n int, at func(V) time.Time) map[string]V {
	if len(m) <= n {
		return m
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y string) int { return at(m[y]).Compare(at(m[x])) })
	out := make(map[string]V, n)
	for _, k := range keys[:n] {
		out[k] = m[k]
	}
	return out
}

func (t *agentTracker) Poll(_ context.Context) ([]event.Agent, []event.Workflow, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	dir, ok := t.a.sessionDir(t.id)
	if !ok {
		return nil, nil, nil
	}
	t.parent.scan(dir + ".jsonl")
	foundAgents, foundRuns := discover(dir)
	for id := range t.agents {
		if _, ok := foundAgents[id]; !ok {
			delete(t.agents, id)
		}
	}
	for id := range t.runs {
		if _, ok := foundRuns[id]; !ok {
			delete(t.runs, id)
		}
	}
	for id, f := range foundAgents {
		s := t.agents[id]
		if s == nil || s.path != f.path {
			s = &agentScan{id: id, runID: f.runID, path: f.path, tail: jsonl.Tailer{Path: f.path}}
			t.agents[id] = s
		}
		s.mod = f.mod
		s.scan()
	}
	for id, mod := range foundRuns {
		r := t.runs[id]
		if r == nil {
			r = &runScan{id: id, agents: map[string]*journalAgent{}, byKey: map[string]string{}, progress: map[string]progressItem{}}
			r.journal.Path = filepath.Join(dir, "subagents", "workflows", id, "journal.jsonl")
			t.runs[id] = r
		}
		r.scan(dir)
		r.mod = later(mod, r.journalMod)
	}
	return t.snapshot()
}

func (s *agentScan) scan() {
	if !s.metaOK {
		if b, err := os.ReadFile(strings.TrimSuffix(s.path, ".jsonl") + ".meta.json"); err == nil {
			s.metaOK = json.Unmarshal(b, &s.meta) == nil
		}
	}
	if s.tail.OnReset == nil {
		s.tail.OnReset = func() { s.sum = agentSummary{} } // the file was replaced: fold it again
	}
	_, _ = s.tail.Each(s.sum.feed)
}

func (r *runScan) scan(dir string) {
	if r.journal.OnReset == nil {
		r.journal.OnReset = func() {
			r.order, r.agents, r.byKey, r.lastPhase = nil, map[string]*journalAgent{}, map[string]string{}, ""
		}
	}
	_, _ = r.journal.Each(r.feedJournal) // a run may have no journal yet, or only its summary
	if fi, err := os.Stat(r.journal.Path); err == nil {
		r.journalMod = fi.ModTime()
	}
	path := filepath.Join(dir, "workflows", r.id+".json")
	// The summary is written once at the end, possibly in place: parse it again whenever it changes,
	// and keep the previous parse while a write leaves it incomplete.
	if fi, err := os.Stat(path); err == nil {
		stamp := [2]int64{fi.Size(), fi.ModTime().UnixNano()}
		if stamp != r.fileStamp {
			if b, err := os.ReadFile(path); err == nil {
				var f runFile
				if json.Unmarshal(b, &f) == nil {
					r.file, r.fileStamp = &f, stamp
					clear(r.progress)
					for _, p := range f.Progress {
						if p.Type == "workflow_agent" && p.AgentID != "" {
							r.progress[p.AgentID] = p
						}
					}
				}
			}
		}
	}
	if r.file == nil && r.name == "" {
		matches, _ := filepath.Glob(filepath.Join(dir, "workflows", "scripts", "*-"+r.id+".js"))
		if len(matches) > 0 {
			r.name = strings.TrimSuffix(filepath.Base(matches[0]), "-"+r.id+".js")
		}
	}
}

func (r *runScan) feedJournal(line []byte) {
	var j journalRecord
	if json.Unmarshal(line, &j) != nil || j.AgentID == "" {
		return
	}
	ja := r.agents[j.AgentID]
	if ja == nil {
		if len(r.agents) >= maxAgents {
			return
		}
		ja = &journalAgent{}
		r.agents[j.AgentID] = ja
		r.order = append(r.order, j.AgentID)
	}
	switch j.Type {
	case "started":
		ja.label, ja.phase = firstNonEmpty(j.Label, ja.label), firstNonEmpty(j.Phase, ja.phase)
		if j.Phase != "" {
			r.lastPhase = j.Phase
		}
		if j.Key != "" {
			if prev, ok := r.byKey[j.Key]; ok && prev != j.AgentID {
				if pa := r.agents[prev]; pa != nil {
					pa.superseded = true
				}
			}
			r.byKey[j.Key] = j.AgentID
		}
	case "result":
		ja.ended, ja.failed = true, hasValue(j.Error)
	case "error", "failed", "failure":
		ja.ended, ja.failed = true, true
	}
}

func hasValue(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null")) && !bytes.Equal(raw, []byte("false"))
}

// terminalStatus: a run status after which no agent of the run still works.
func terminalStatus(s string) bool { return s != "" && s != "running" && s != "pending" }

// snapshot builds the agents and workflows from what the scans hold.
func (t *agentTracker) snapshot() ([]event.Agent, []event.Workflow, error) {
	limit := staleAfter
	if t.a.parentLive(t.id) {
		limit = staleLiveAfter
	}
	now := time.Now()
	stale := func(at time.Time) bool { return now.Sub(at) > limit }
	hidden := func(runID, id string) bool { r := t.runs[runID]; return r != nil && r.hidden(id) }

	var agents []event.Agent
	seen := map[string]bool{}
	for id, s := range t.agents {
		seen[id] = true
		if s.runID != "" && hidden(s.runID, id) {
			continue
		}
		agents = append(agents, t.agent(s, stale))
	}
	// Workflow agents the journal started before their transcript appeared: the journal's last write is
	// their activity, so they too go stale.
	for _, r := range t.runs {
		for _, id := range r.order {
			if seen[id] || r.hidden(id) {
				continue
			}
			seen[id] = true
			agents = append(agents, t.agent(&agentScan{id: id, runID: r.id, mod: r.journalMod}, stale))
		}
	}
	slices.SortFunc(agents, func(x, y event.Agent) int {
		return cmpStrings(x.StartedAt, y.StartedAt, x.ID, y.ID)
	})

	byRun := map[string][]event.Agent{}
	for _, ag := range agents {
		if ag.RunID != "" {
			byRun[ag.RunID] = append(byRun[ag.RunID], ag)
		}
	}
	var runs []event.Workflow
	for _, r := range t.runs {
		runs = append(runs, r.workflow(byRun[r.id], t.runNote(r), stale))
	}
	slices.SortFunc(runs, func(x, y event.Workflow) int {
		return cmpStrings(x.StartedAt, y.StartedAt, x.RunID, y.RunID)
	})
	return agents, runs, nil
}

func cmpStrings(a1, b1, a2, b2 string) int {
	if c := strings.Compare(a1, b1); c != 0 {
		return c
	}
	return strings.Compare(a2, b2)
}

func (t *agentTracker) agent(s *agentScan, stale func(time.Time) bool) event.Agent {
	sum := s.sum
	ag := event.Agent{
		ID: s.id, Kind: event.KindSubagent, RunID: s.runID,
		Description: s.meta.Description, AgentType: s.meta.AgentType, Phase: s.meta.WorkflowPhase,
		Model: firstNonEmpty(sum.model, s.meta.Model), ToolUseID: s.meta.ToolUseID,
		StartedAt: event.Timestamp(sum.started), UpdatedAt: event.Timestamp(sum.updated),
		LastAction: sum.lastAction, ToolCount: sum.tools,
	}
	if sum.hasTokens {
		ag.Tokens = event.Ptr(sum.tokens)
	}
	ag.State = event.AgentRunning
	if sum.finished {
		ag.State, ag.EndedAt = event.AgentDone, ag.UpdatedAt
	} else if n, ok := t.parent.note(s.id, sum.updated); ok && s.runID == "" {
		// Stopped without a final answer (killed, stopped, interrupted), or a final answer the
		// transcript does not end on: the parent's notification tells.
		ag.State, ag.EndedAt = event.AgentFailed, event.Timestamp(n.at)
		if n.status == "completed" {
			ag.State = event.AgentDone
		}
	}
	activity := later(sum.updated, s.mod)
	if s.runID != "" {
		ag.Kind = event.KindWorkflow
		r := t.runs[s.runID]
		var ja journalAgent
		var p progressItem
		var runStatus string
		if r != nil {
			if j := r.agents[s.id]; j != nil {
				ja = *j
			}
			p = r.progress[s.id]
			runStatus = r.status(t.runNote(r))
		}
		ag.Phase = firstNonEmpty(ja.phase, ag.Phase, p.PhaseTitle)
		ag.Description = firstNonEmpty(ag.Description, ja.label, p.Label)
		ag.Label = firstNonEmpty(ja.label, p.Label)
		ag.Model = firstNonEmpty(ag.Model, p.Model)
		ag.LastAction = firstNonEmpty(ag.LastAction, event.Truncate(event.OneLine(p.LastToolSummary), lastActionLen))
		if p.ToolCalls != nil { // the run's own counts, once it wrote them
			ag.ToolCount = *p.ToolCalls
		}
		if p.Tokens != nil {
			ag.Tokens = p.Tokens
		}
		if ag.StartedAt == "" && p.StartedAt > 0 {
			ag.StartedAt = event.Timestamp(time.UnixMilli(p.StartedAt))
		}
		// The journal decides: a workflow agent ends with a structured result, not a final answer.
		ended := ja.ended || p.State == "done" || p.State == "failed" || p.State == "error"
		failed := ja.failed || p.State == "failed" || p.State == "error"
		switch {
		case failed:
			ag.State = event.AgentFailed
		case ended:
			ag.State = event.AgentDone
		case terminalStatus(runStatus):
			ag.State = event.AgentFailed // the run ended without this agent's result
		default:
			ag.State = event.AgentRunning
		}
		ag.EndedAt = ""
		if ag.State != event.AgentRunning {
			// The run's own last summary (the result's) says more than "StructuredOutput".
			if p.LastToolSummary != "" {
				ag.LastAction = event.Truncate(event.OneLine(p.LastToolSummary), lastActionLen)
			}
			ag.EndedAt = ag.UpdatedAt
			if p.StartedAt > 0 && p.DurationMs > 0 {
				ag.EndedAt = event.Timestamp(time.UnixMilli(p.StartedAt + p.DurationMs))
			}
		}
	}
	if ag.State == event.AgentRunning && !activity.IsZero() && stale(activity) {
		ag.State, ag.EndedAt = event.AgentFailed, ag.UpdatedAt
	}
	ag.Label = firstNonEmpty(ag.Label, ag.Description, ag.AgentType, ag.ID)
	return ag
}

// runNote is the task notification of a run's Workflow call that came after the run's last write.
func (t *agentTracker) runNote(r *runScan) *taskNote {
	task, ok := t.parent.runTask[r.id]
	if !ok {
		return nil
	}
	if n, ok := t.parent.note(task, r.journalMod); ok {
		return &n
	}
	return nil
}

// status is the run's own status: its summary's, else the one its task notification gave (a run
// stopped or killed before it wrote a summary), else "".
func (r *runScan) status(n *taskNote) string {
	if f := r.summary(); f != nil {
		return f.Status
	}
	if n != nil {
		return n.status
	}
	return ""
}

func (r *runScan) workflow(agents []event.Agent, n *taskNote, stale func(time.Time) bool) event.Workflow {
	w := event.Workflow{RunID: r.id, Name: r.name, Phases: []event.WorkflowPhase{}, Status: "running", CurrentPhase: r.lastPhase}
	running := false
	first, last := time.Time{}, r.mod // a run whose agents have no transcript yet goes stale too
	for _, ag := range agents {
		switch ag.State {
		case event.AgentDone:
			w.AgentsDone++
		case event.AgentFailed:
			w.AgentsFailed++
		default:
			running = true
		}
		if t, err := time.Parse(time.RFC3339Nano, ag.StartedAt); err == nil && (first.IsZero() || t.Before(first)) {
			first = t
		}
		if t, err := time.Parse(time.RFC3339Nano, ag.UpdatedAt); err == nil && t.After(last) {
			last = t
		}
	}
	w.AgentsTotal = len(agents)
	w.StartedAt = event.Timestamp(first)
	if r.file != nil {
		w.Name = firstNonEmpty(r.file.WorkflowName, w.Name) // an earlier attempt's summary still names it
	}
	if f := r.summary(); f != nil {
		w.Name = firstNonEmpty(f.WorkflowName, w.Name)
		w.Summary = f.Summary
		if f.Phases != nil {
			w.Phases = f.Phases
		}
		w.Status = firstNonEmpty(f.Status, w.Status)
		w.AgentsTotal = max(w.AgentsTotal, f.AgentCount)
		w.Tokens, w.ToolCalls, w.DurationMs = f.TotalTokens, f.TotalToolCalls, f.DurationMs
		if f.StartTime > 0 {
			w.StartedAt = event.Timestamp(time.UnixMilli(f.StartTime))
			if f.DurationMs != nil && terminalStatus(f.Status) {
				w.EndedAt = event.Timestamp(time.UnixMilli(f.StartTime + *f.DurationMs))
			}
		}
		if w.CurrentPhase == "" {
			for _, p := range f.Progress {
				if p.Type == "workflow_phase" {
					w.CurrentPhase = p.Title
				}
			}
		}
	} else if n != nil {
		w.Status = n.status
		w.EndedAt = event.Timestamp(n.at)
	} else if !running && !last.IsZero() && stale(last) {
		w.Status = "interrupted" // no summary, nothing running, and nothing written for long
	}
	return w
}

// agentPath finds an agent's transcript in a session directory.
func (a *Adapter) agentPath(id, agentID string) (string, string, bool) {
	dir, ok := a.sessionDir(id)
	if !ok || !provider.ValidAgentID(agentID) {
		return "", "", false
	}
	name := "agent-" + agentID + ".jsonl"
	if p := filepath.Join(dir, "subagents", name); fileExists(p) {
		return p, "", true
	}
	// agentID is checked above, so the pattern has no metacharacters of its own.
	matches, _ := filepath.Glob(filepath.Join(dir, "subagents", "workflows", "*", name))
	for _, p := range matches {
		return p, filepath.Base(filepath.Dir(p)), true
	}
	return "", "", false
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// HasAgent reports whether a session has an agent of this id.
func (a *Adapter) HasAgent(_ context.Context, id, agentID string) bool {
	_, _, ok := a.agentPath(id, agentID)
	return ok
}

// FollowAgent implements provider.AgentAdapter: one agent's transcript in the session vocabulary.
func (a *Adapter) FollowAgent(_ context.Context, id, agentID string) (provider.Follower, error) {
	p, runID, ok := a.agentPath(id, agentID)
	if !ok {
		return nil, provider.ErrAgentNotFound
	}
	parser := NewParser(id)
	parser.Sidechain = true
	f := &agentFollower{agentID: agentID, tail: &jsonl.Tailer{Path: p}, parser: parser}
	if runID != "" {
		f.journal = &jsonl.Tailer{Path: filepath.Join(filepath.Dir(p), "journal.jsonl")}
	}
	return f, nil
}

// AgentLabel names a session's agent for a permission request: its description, else "".
func (a *Adapter) AgentLabel(id, agentID string) string {
	p, runID, ok := a.agentPath(id, agentID)
	if !ok {
		return ""
	}
	var m agentMeta
	if b, err := os.ReadFile(strings.TrimSuffix(p, ".jsonl") + ".meta.json"); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	if m.Description == "" && runID != "" {
		r := &runScan{agents: map[string]*journalAgent{}}
		r.journal.Path = filepath.Join(filepath.Dir(p), "journal.jsonl")
		_, _ = r.journal.Each(r.feedJournal)
		if j := r.agents[agentID]; j != nil {
			return j.label
		}
	}
	return firstNonEmpty(m.Description, m.AgentType)
}

// agentForToolUse finds the subagent that a parent tool call (the Agent tool's tool_use id) started.
func (a *Adapter) agentForToolUse(id, toolUseID string) (agentID, label string) {
	dir, ok := a.sessionDir(id)
	if !ok || toolUseID == "" {
		return "", ""
	}
	metas, _ := filepath.Glob(filepath.Join(dir, "subagents", "agent-*.meta.json"))
	for _, p := range metas {
		var m agentMeta
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &m) != nil || m.ToolUseID != toolUseID {
			continue
		}
		agentID = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "agent-"), ".meta.json")
		return agentID, firstNonEmpty(m.Description, m.AgentType)
	}
	return "", ""
}

// agentFollower tails one agent transcript. Agent transcripts have no turn_duration record: the turn
// ends at a final answer, or, for a workflow agent, at its result in the run's journal.
type agentFollower struct {
	mu      sync.Mutex
	agentID string
	tail    *jsonl.Tailer
	parser  *Parser
	sum     agentSummary
	journal *jsonl.Tailer
	result  bool // the journal has this agent's result

	backlogDone bool
}

func (f *agentFollower) Poll(_ context.Context) ([]event.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var msgs []event.Message
	fed := false
	if f.tail.OnReset == nil {
		f.tail.OnReset = func() { // replaced: parse it again, as a session transcript is
			f.parser = NewParser(f.parser.SessionID)
			f.parser.Sidechain = true
			f.sum = agentSummary{}
		}
	}
	_, err := f.tail.Each(func(line []byte) {
		fed = true
		f.sum.feed(line)
		msgs = append(msgs, f.parser.Feed(line)...)
	})
	if f.journal != nil && !f.result {
		_, _ = f.journal.Each(func(line []byte) {
			var j journalRecord
			if json.Unmarshal(line, &j) == nil && j.AgentID == f.agentID && j.Type != "started" {
				f.result = true
			}
		})
	}
	// A live agent may still flush records after its final answer: wait for a quiet poll. The backlog of
	// one that ended closes at once.
	backlog := !f.backlogDone
	f.backlogDone = true
	if (backlog || !fed) && f.parser.InTurn() && (f.sum.finished || f.result) {
		msgs = append(msgs, f.parser.EndTurn()...)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return msgs, err
	}
	return msgs, nil
}

var (
	_ provider.AgentAdapter = (*Adapter)(nil)
	_ provider.Follower     = (*agentFollower)(nil)
)
