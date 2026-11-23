package codex

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/provider"
)

// Parser turns rollout records into the message vocabulary (docs/protocols/codex.md §5). The history mode
// of the session_meta line picks the source of prompts and answers (legacy event_msg user_message /
// agent_message, or paginated item_completed), so a thread never shows them twice; tools always come
// from the response_item calls and their outputs, paired by call_id. A rollout holds no token deltas
// and no approval requests (§3.4): a followed session shows whole answers and finished tools only.
type Parser struct {
	SessionID string

	paginated bool
	inTurn    bool
	prompted  bool // the open turn has its user_prompt
	textOpen  bool
	lastText  string
	tools     map[string]toolCall
	// Token totals: the thread's cumulative usage when the turn started and now.
	base, total usage
	hasTotal    bool
}

type toolCall struct {
	name string
	args map[string]any
}

func NewParser(id string) *Parser { return &Parser{SessionID: id, tools: map[string]toolCall{}} }

func (p *Parser) InTurn() bool { return p.inTurn }

func (p *Parser) Feed(line []byte) []event.Message {
	r, pl, ok := parseRecord(line)
	if !ok {
		return nil
	}
	switch r.Type {
	case "session_meta":
		if pl.HistoryMode != "" {
			p.paginated = pl.HistoryMode == "paginated"
		}
	case "event_msg":
		return p.event(pl)
	case "response_item":
		return p.item(pl)
	case "compacted":
		return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
	}
	return nil
}

func (p *Parser) event(pl payload) []event.Message {
	if t, ok := userText(pl, p.paginated); ok {
		var msgs []event.Message
		if p.inTurn && p.prompted { // a message sent while the turn ran (steer): same turn
			return []event.Message{event.UserPrompt{Text: t}}
		}
		if !p.inTurn {
			msgs = p.openTurn()
		}
		p.prompted = true
		return append([]event.Message{event.UserPrompt{Text: t}}, msgs...)
	}
	if t, ok := agentText(pl, p.paginated); ok {
		if strings.TrimSpace(t) == "" {
			return nil
		}
		msgs := p.ensureTurn()
		if p.textOpen {
			t = "\n\n" + t
		}
		p.textOpen, p.lastText = true, strings.TrimPrefix(t, "\n\n")
		return append(msgs, event.TextDelta{Text: t})
	}
	switch pl.Type {
	case "task_started", "turn_started":
		if p.inTurn {
			return nil
		}
		return p.openTurn()
	case "token_count":
		if pl.Info != nil && pl.Info.Total != nil {
			if !p.hasTotal && pl.Info.Last != nil { // following from the middle: count from this request
				p.base = usage{Input: pl.Info.Total.Input - pl.Info.Last.Input, Output: pl.Info.Total.Output - pl.Info.Last.Output}
			}
			p.total, p.hasTotal = *pl.Info.Total, true
		}
	case "task_complete", "turn_complete":
		if !p.inTurn {
			return nil
		}
		text := p.lastText
		if pl.LastAgentMessage != nil && *pl.LastAgentMessage != "" {
			text = *pl.LastAgentMessage
		}
		if msg := errorText(pl.Error); msg != "" {
			return append([]event.Message{event.Error{Message: msg}}, p.endTurn(false, msg, pl.DurationMs)...)
		}
		return p.endTurn(true, text, pl.DurationMs)
	case "turn_aborted":
		if !p.inTurn {
			return nil
		}
		text := "Interrupted by user"
		if pl.Reason != "" && pl.Reason != "interrupted" {
			text = "Turn ended: " + pl.Reason
		}
		return p.endTurn(false, text, pl.DurationMs)
	case "context_compacted":
		return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
	}
	return nil
}

// errorText reads task_complete.error: a string, an object with a message, or null.
func errorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Message != "" {
		return o.Message
	}
	return string(raw)
}

func (p *Parser) item(pl payload) []event.Message {
	switch pl.Type {
	case "function_call":
		args := map[string]any{}
		_ = json.Unmarshal([]byte(pl.Arguments), &args)
		return p.startTool(pl.CallID, pl.Name, normalizeArgs(pl.Name, args))
	case "custom_tool_call":
		return p.startTool(pl.CallID, pl.Name, customArgs(pl.Name, pl.Input))
	case "local_shell_call":
		args := map[string]any{}
		if pl.Action != nil {
			args["command"] = commandString(pl.Action.Command)
		}
		return p.startTool(pl.CallID, "shell", args)
	case "function_call_output", "custom_tool_call_output":
		call, ok := p.tools[pl.CallID]
		if !ok {
			call = toolCall{name: "tool"}
		}
		delete(p.tools, pl.CallID)
		return append(p.ensureTurn(), event.ToolEnd{Name: call.name, ToolID: pl.CallID, Summary: event.Summarize(call.name, call.args),
			Detail: event.ToolDetail{Input: call.args, Output: event.Truncate(outputText(pl.Output), maxOutput)}})
	case "web_search_call":
		args := map[string]any{}
		if pl.Action != nil && pl.Action.Query != "" {
			args["query"] = pl.Action.Query
		}
		id := pl.CallID
		if id == "" {
			id = pl.ID
		}
		msgs := p.ensureTurn()
		p.textOpen = false
		return append(msgs, event.ToolStart{Name: "web_search", ToolID: id},
			event.ToolEnd{Name: "web_search", ToolID: id, Summary: event.Summarize("websearch", args), Detail: event.ToolDetail{Input: args}})
	}
	return nil
}

func (p *Parser) startTool(id, name string, args map[string]any) []event.Message {
	msgs := p.ensureTurn()
	p.textOpen = false
	p.tools[id] = toolCall{name: name, args: args}
	return append(msgs, event.ToolStart{Name: name, ToolID: id})
}

// normalizeArgs gives shell calls a string "command" (Codex passes an argv, usually ["bash", "-lc",
// "<script>"]), so summaries and permission details show the command line.
func normalizeArgs(name string, args map[string]any) map[string]any {
	switch v := args["command"].(type) {
	case []any:
		argv := make([]string, 0, len(v))
		for _, a := range v {
			s, _ := a.(string)
			argv = append(argv, s)
		}
		args["command"] = commandString(argv)
	case nil:
		if cmd, ok := args["cmd"].(string); ok { // exec_command
			args["command"] = cmd
		}
	}
	return args
}

// commandString shows an argv as a command line: the script of "bash -lc <script>", else the words.
func commandString(argv []string) string {
	if len(argv) == 3 && (argv[1] == "-lc" || argv[1] == "-c") {
		return argv[2]
	}
	return strings.Join(argv, " ")
}

// customArgs reads a freeform tool's input; for apply_patch the first file the patch touches is its path.
func customArgs(name, input string) map[string]any {
	args := map[string]any{"input": input}
	if name == "apply_patch" {
		if path := patchPath(input); path != "" {
			args["path"] = path
		}
	}
	return args
}

// patchPath finds the first "*** Add|Update|Delete File: <path>" line of an apply_patch body.
func patchPath(patch string) string {
	for _, l := range strings.Split(patch, "\n") {
		for _, h := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(l), h); ok {
				return strings.TrimSpace(rest)
			}
		}
	}
	return ""
}

// outputText reads a tool output: a string (sometimes JSON {"output": …}), a content-item array, or an
// object with content.
func outputText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		var wrapped struct {
			Output *string `json:"output"`
		}
		if strings.HasPrefix(strings.TrimSpace(s), "{") && json.Unmarshal([]byte(s), &wrapped) == nil && wrapped.Output != nil {
			return *wrapped.Output
		}
		return s
	}
	if t := contentText(raw); t != "" {
		return t
	}
	var o struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &o) == nil && len(o.Content) > 0 {
		return contentText(o.Content)
	}
	return ""
}

func (p *Parser) openTurn() []event.Message {
	p.inTurn, p.prompted, p.textOpen, p.lastText = true, false, false, ""
	p.base = p.total
	return []event.Message{p.status(event.StateBusy)}
}

func (p *Parser) ensureTurn() []event.Message {
	if p.inTurn {
		return nil
	}
	return p.openTurn()
}

// EndTurn closes a turn the rollout will not close (the process ended mid-turn).
func (p *Parser) EndTurn() []event.Message {
	if !p.inTurn {
		return nil
	}
	return p.endTurn(true, p.lastText, nil)
}

func (p *Parser) endTurn(success bool, text string, durationMs *int64) []event.Message {
	in, out := max(0, p.total.Input-p.base.Input), max(0, p.total.Output-p.base.Output)
	r := event.Result{Success: success, Text: text, SessionID: p.SessionID, Provider: Name, InputTokens: &in, OutputTokens: &out,
		DurationMs: durationMs}
	p.inTurn, p.prompted, p.textOpen = false, false, false
	p.base = p.total
	return []event.Message{r, p.status(event.StateIdle)}
}

func (p *Parser) status(state string) event.Status {
	return event.Status{State: state, SessionID: p.SessionID, Provider: Name}
}

// follower tails a rollout. A turn still open when no process holds the thread is closed. While agentd
// hosts the session the app-server's events are the source and the follower only keeps its place.
type follower struct {
	mu          sync.Mutex
	a           *Adapter
	id          string
	tail        *jsonl.Tailer
	parser      *Parser
	skipBacklog bool  // hosted earlier in this run: the hub has the content...
	skipUntil   int64 // ...up to this rollout size (when the process ended), when known
}

func (f *follower) ensureTail() bool {
	if f.tail == nil {
		if file, ok := f.a.find(f.id); ok {
			f.tail = &jsonl.Tailer{Path: file.path}
			f.parser = NewParser(f.id)
		}
	}
	return f.tail != nil
}

// newParser starts over, keeping the history mode (the session_meta line is read only once).
func (f *follower) newParser() {
	p := NewParser(f.id)
	if f.parser != nil {
		p.paginated, p.total, p.base, p.hasTotal = f.parser.paginated, f.parser.total, f.parser.total, f.parser.hasTotal
	}
	f.parser = p
}

func (f *follower) Poll(_ context.Context) ([]event.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.a.IsHosted(f.id) || (f.skipBacklog && f.skipUntil <= 0) {
		f.skipBacklog = false
		f.skip()
		return nil, nil
	}
	if !f.ensureTail() {
		return nil, nil
	}
	if f.skipBacklog { // skip the process's part, publish what a terminal wrote after it
		f.skipBacklog = false
		f.tail.Limit = f.skipUntil
		lines, _, _ := f.tail.Next()
		for _, l := range lines {
			f.parser.Feed(l)
		}
		f.newParser() // as drain: the process's turns are over
	}
	lines, reset, err := f.tail.Next()
	if reset {
		f.parser = NewParser(f.id)
	}
	var msgs []event.Message
	for _, l := range lines {
		msgs = append(msgs, f.parser.Feed(l)...)
	}
	if f.parser.InTurn() && len(lines) == 0 {
		if s, ok, _ := f.a.Lookup(context.Background(), f.id); ok && s.Liveness == provider.Ended {
			msgs = append(msgs, f.parser.EndTurn()...)
		}
	}
	return msgs, err
}

// skip feeds new lines to the parser without publishing them.
func (f *follower) skip() {
	if !f.ensureTail() {
		return
	}
	lines, _, _ := f.tail.Next()
	for _, l := range lines {
		f.parser.Feed(l)
	}
}

// drain catches up after a hosted process ended and resets the turn state.
func (f *follower) drain() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skip()
	if f.parser != nil {
		f.newParser()
	}
}
