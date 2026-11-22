package claude

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/event"
)

// record is the part of a transcript line agentd reads (docs/server-protocols.md §1).
type record struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	SessionID        string          `json:"sessionId"`
	Cwd              string          `json:"cwd"`
	Version          string          `json:"version"`
	Timestamp        string          `json:"timestamp"`
	IsMeta           bool            `json:"isMeta"`
	IsSidechain      bool            `json:"isSidechain"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	IsAPIError       bool            `json:"isApiErrorMessage"`
	Origin           *origin         `json:"origin"`
	Message          *message        `json:"message"`
	ToolUseResult    json.RawMessage `json:"toolUseResult"`
	DurationMs       int64           `json:"durationMs"`
	AITitle          string          `json:"aiTitle"`
	LastPrompt       string          `json:"lastPrompt"`
}

type origin struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Body string `json:"body"`
}

type message struct {
	ID      string          `json:"id"`
	Role    string          `json:"role"`
	Model   string          `json:"model"`
	Content json.RawMessage `json:"content"`
	Usage   *usage          `json:"usage"`
	// StopReason is end_turn on a final answer (subagent transcripts have no turn_duration record).
	StopReason string `json:"stop_reason"`
}

type usage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// blocks decodes array content; nil for string content.
func (m *message) blocks() []block {
	if m == nil || len(m.Content) == 0 || m.Content[0] != '[' {
		return nil
	}
	var bs []block
	_ = json.Unmarshal(m.Content, &bs)
	return bs
}

func (m *message) text() (string, bool) {
	if m == nil || len(m.Content) == 0 || m.Content[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(m.Content, &s) != nil {
		return "", false
	}
	return s, true
}

const (
	interruptedText   = "[Request interrupted by user"
	maxOutput         = 4096 // tool_end.detail.output cap, in runes
	maxNotification   = 300
	commandNamePrefix = "<command-name>"
)

var (
	commandNameRe = regexp.MustCompile(`<command-name>([^<]*)</command-name>`)
	commandArgsRe = regexp.MustCompile(`<command-args>([^<]*)</command-args>`)
	taskNumberRe  = regexp.MustCompile(`#(\d+)`)
	tagRe         = regexp.MustCompile(`<[^>]+>`)
)

// Parser turns transcript records into the message vocabulary. It keeps the turn state: transcripts
// carry no explicit turn start, so a prompt opens a turn, and turn_duration (TUI), an interrupt or the
// next prompt closes it.
type Parser struct {
	SessionID string
	// StreamText leaves assistant text to the caller: a hosted process streams it token by token, and
	// its assistant records only repeat it.
	StreamText bool
	// Sidechain parses a subagent transcript, whose records are all sidechain records (the main
	// transcript's parser skips them).
	Sidechain bool

	inTurn    bool
	turnStart time.Time
	lastText  string
	textOpen  bool // the previous message was assistant text: the next text block needs a separator
	tools     map[string]toolCall
	usage     map[string]usage // per API message id: records repeat the usage of their message
	tasks     []task           // TaskCreate/TaskUpdate or TodoWrite state, for task_progress
}

type toolCall struct {
	name  string
	input map[string]any
}

type task struct {
	id, subject, active, status string
}

func NewParser(sessionID string) *Parser {
	return &Parser{SessionID: sessionID, tools: map[string]toolCall{}, usage: map[string]usage{}}
}

// InTurn reports whether a turn is open.
func (p *Parser) InTurn() bool { return p.inTurn }

// TurnStart is when the open turn began (its first record's timestamp).
func (p *Parser) TurnStart() time.Time { return p.turnStart }

// TurnStats returns how long the open turn has run and its token counts so far.
func (p *Parser) TurnStats(now time.Time) event.RunningStats {
	in, out := p.tokens()
	return event.RunningStats{DurationMs: now.Sub(p.turnStart).Milliseconds(), InputTokens: in, OutputTokens: out}
}

func (p *Parser) tokens() (in, out int64) {
	for _, u := range p.usage {
		in += u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
		out += u.OutputTokens
	}
	return in, out
}

// Feed parses one transcript line.
func (p *Parser) Feed(line []byte) []event.Message {
	var r record
	if json.Unmarshal(line, &r) != nil || r.IsSidechain != p.Sidechain {
		return nil
	}
	switch r.Type {
	case "user":
		return p.user(&r)
	case "assistant":
		return p.assistant(&r)
	case "system":
		switch r.Subtype {
		case "turn_duration":
			if !p.inTurn {
				return nil
			}
			return p.endTurn(true, p.lastText, &r.DurationMs)
		case "compact_boundary":
			return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
		}
	}
	return nil
}

// EndTurn closes an open turn that the transcript will not close (a -p session that went idle, or a
// session that ended mid-turn).
func (p *Parser) EndTurn() []event.Message {
	if !p.inTurn {
		return nil
	}
	return p.endTurn(true, p.lastText, nil)
}

// startTurn opens a turn; callers close an open one first.
func (p *Parser) startTurn(r *record) []event.Message {
	p.inTurn = true
	p.turnStart = parseTime(r.Timestamp)
	p.lastText, p.textOpen = "", false
	clear(p.usage)
	return []event.Message{event.Status{State: event.StateBusy, SessionID: p.SessionID, Provider: Name}}
}

// beginTurn opens a turn that the caller announces itself (a hosted prompt).
func (p *Parser) beginTurn() {
	p.inTurn, p.turnStart = true, time.Now()
	p.lastText, p.textOpen = "", false
	clear(p.usage)
}

// closeTurn ends the turn without messages (the hosted result says it all).
func (p *Parser) closeTurn() {
	p.inTurn, p.textOpen = false, false
	clear(p.usage)
}

func (p *Parser) ensureTurn(r *record) []event.Message {
	if p.inTurn {
		return nil
	}
	return p.startTurn(r)
}

func (p *Parser) endTurn(success bool, text string, durationMs *int64) []event.Message {
	in, out := p.tokens()
	res := event.Result{
		Success: success, Text: text, SessionID: p.SessionID, Provider: Name,
		DurationMs: durationMs, InputTokens: &in, OutputTokens: &out,
	}
	p.inTurn, p.textOpen = false, false
	clear(p.usage)
	return []event.Message{res, event.Status{State: event.StateIdle, SessionID: p.SessionID, Provider: Name}}
}

func (p *Parser) user(r *record) []event.Message {
	if r.IsCompactSummary || r.Message == nil {
		return nil
	}
	if r.IsMeta {
		return p.injected(r)
	}
	if s, ok := r.Message.text(); ok {
		return p.userText(r, s)
	}
	var out, prompt []string
	var msgs []event.Message
	for _, b := range r.Message.blocks() {
		switch b.Type {
		case "tool_result":
			msgs = append(msgs, p.toolResult(r, b)...)
		case "text":
			if strings.HasPrefix(b.Text, interruptedText) {
				out = append(out, b.Text)
				continue
			}
			prompt = append(prompt, b.Text)
		case "image":
			prompt = append(prompt, "[image]")
		}
	}
	if len(out) > 0 && p.inTurn {
		msgs = append(msgs, p.endTurn(false, "Interrupted by user", nil)...)
	}
	if len(prompt) > 0 {
		msgs = append(msgs, p.prompt(r, strings.Join(prompt, "\n"))...)
	}
	return msgs
}

// userText handles a user record with string content: a typed prompt, a slash command, or a record
// Claude Code writes on the user's behalf.
func (p *Parser) userText(r *record, s string) []event.Message {
	switch {
	case strings.HasPrefix(s, interruptedText):
		if p.inTurn {
			return p.endTurn(false, "Interrupted by user", nil)
		}
		return nil
	case r.Origin != nil && r.Origin.Kind == "task-notification", strings.HasPrefix(s, "<task-notification>"):
		msgs := p.ensureTurn(r)
		return append(msgs, event.Notification{Title: "Background task", Message: event.Truncate(event.OneLine(tagRe.ReplaceAllString(s, " ")), maxNotification)})
	case strings.HasPrefix(s, "<local-command-"), strings.HasPrefix(s, "<bash-"):
		return nil // output of a slash command or ! command shown in the TUI
	case strings.Contains(s, commandNamePrefix):
		cmd := ""
		if m := commandNameRe.FindStringSubmatch(s); m != nil {
			cmd = m[1]
		}
		if m := commandArgsRe.FindStringSubmatch(s); m != nil && strings.TrimSpace(m[1]) != "" {
			cmd += " " + strings.TrimSpace(m[1])
		}
		if cmd == "" {
			return nil
		}
		return p.prompt(r, cmd)
	}
	return p.prompt(r, s)
}

func (p *Parser) prompt(r *record, text string) []event.Message {
	var msgs []event.Message
	if p.inTurn {
		// A new prompt while a turn is open: the previous one ended without a marker (-p sessions).
		msgs = p.endTurn(true, p.lastText, nil)
	}
	// user_prompt before the busy status: clients show the prompt as the start of the turn.
	msgs = append(msgs, event.UserPrompt{Text: text})
	return append(msgs, p.startTurn(r)...)
}

// injected handles isMeta user records: peer messages and Stop-hook feedback start a turn and are shown
// as notifications; the rest (skill bodies, caveats, attachments) is context for the model only.
func (p *Parser) injected(r *record) []event.Message {
	s, _ := r.Message.text()
	if s == "" {
		for _, b := range r.Message.blocks() {
			if b.Type == "text" {
				s = b.Text
				break
			}
		}
	}
	var n event.Notification
	switch {
	case r.Origin != nil && r.Origin.Kind == "peer":
		n = event.Notification{Title: "Message from another session", Message: firstNonEmpty(r.Origin.Body, peerBody(s))}
		if r.Origin.Name != "" {
			n.Title = "Message from " + r.Origin.Name
		}
	case strings.HasPrefix(s, "Stop hook feedback:"):
		n = event.Notification{Title: "Stop hook", Message: strings.TrimSpace(strings.TrimPrefix(s, "Stop hook feedback:"))}
	default:
		return nil
	}
	n.Message = event.Truncate(n.Message, maxNotification)
	return append(p.ensureTurn(r), n)
}

func (p *Parser) assistant(r *record) []event.Message {
	m := r.Message
	if m == nil {
		return nil
	}
	msgs := p.ensureTurn(r)
	if m.ID != "" && m.Usage != nil {
		p.usage[m.ID] = *m.Usage
	}
	for _, b := range m.blocks() {
		switch b.Type {
		case "text":
			if r.IsAPIError {
				msgs = append(msgs, event.Error{Message: b.Text})
				continue
			}
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
			text := b.Text
			if p.textOpen {
				text = "\n\n" + text
			}
			p.textOpen, p.lastText = true, b.Text
			if !p.StreamText {
				msgs = append(msgs, event.TextDelta{Text: text})
			}
		case "tool_use":
			p.textOpen = false
			input := map[string]any{}
			_ = json.Unmarshal(b.Input, &input)
			p.tools[b.ID] = toolCall{name: b.Name, input: input}
			msgs = append(msgs, event.ToolStart{Name: b.Name, ToolID: b.ID})
			if prog, ok := p.taskInput(b.Name, input); ok {
				msgs = append(msgs, prog)
			}
		}
	}
	return msgs
}

func (p *Parser) toolResult(r *record, b block) []event.Message {
	call, known := p.tools[b.ToolUseID]
	delete(p.tools, b.ToolUseID)
	name := call.name
	if !known {
		name = "tool"
	}
	output := contentText(b.Content)
	end := event.ToolEnd{
		Name: name, ToolID: b.ToolUseID, Summary: event.Summarize(name, call.input),
		Detail: event.ToolDetail{Input: call.input, Output: event.Truncate(output, maxOutput)},
	}
	msgs := append(p.ensureTurn(r), end)
	if name == "TaskCreate" && !b.IsError {
		id := ""
		if m := taskNumberRe.FindStringSubmatch(output); m != nil {
			id = m[1]
		}
		if id == "" {
			id = itoa(len(p.tasks) + 1)
		}
		subject, _ := call.input["subject"].(string)
		active, _ := call.input["activeForm"].(string)
		p.tasks = append(p.tasks, task{id: id, subject: subject, active: active, status: "pending"})
		msgs = append(msgs, p.progress())
	}
	return msgs
}

// taskInput updates the task list from a TodoWrite (legacy) or TaskUpdate call. The Task* input shapes
// were not exercised in the protocol spike; fields are read leniently.
func (p *Parser) taskInput(tool string, input map[string]any) (event.TaskProgress, bool) {
	switch tool {
	case "TodoWrite":
		todos, _ := input["todos"].([]any)
		p.tasks = p.tasks[:0]
		for i, t := range todos {
			m, _ := t.(map[string]any)
			content, _ := m["content"].(string)
			status, _ := m["status"].(string)
			active, _ := m["activeForm"].(string)
			p.tasks = append(p.tasks, task{id: itoa(i + 1), subject: content, active: active, status: status})
		}
		return p.progress(), true
	case "TaskUpdate":
		id := strings.TrimPrefix(toString(input["taskId"]), "#")
		status, _ := input["status"].(string)
		for i := range p.tasks {
			if p.tasks[i].id == id && status != "" {
				p.tasks[i].status = status
				return p.progress(), true
			}
		}
	}
	return event.TaskProgress{}, false
}

func (p *Parser) progress() event.TaskProgress {
	tp := event.TaskProgress{Total: len(p.tasks)}
	for _, t := range p.tasks {
		switch t.status {
		case "completed":
			tp.Completed++
		case "in_progress":
			if tp.Current == "" {
				tp.Current = firstNonEmpty(t.active, t.subject)
			}
		}
	}
	return tp
}

// peerBody takes the message out of the preamble Claude Code wraps around a peer message
// ("Another Claude session sent a message:\n<body>\n\nThis came from ...").
func peerBody(s string) string {
	const intro = "Another Claude session sent a message:"
	if !strings.HasPrefix(s, intro) {
		return s
	}
	body := strings.TrimSpace(strings.TrimPrefix(s, intro))
	if i := strings.Index(body, "\n\nThis came from"); i >= 0 {
		body = body[:i]
	}
	return strings.TrimSpace(body)
}

// contentText flattens a tool_result content (a string or an array of text/image blocks).
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bs []block
	if json.Unmarshal(raw, &bs) != nil {
		return string(raw)
	}
	var parts []string
	for _, b := range bs {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			parts = append(parts, "[image]")
		}
	}
	return strings.Join(parts, "\n")
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Now()
	}
	return t
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return itoa(int(x))
	}
	return ""
}
