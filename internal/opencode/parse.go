package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
)

// Parser turns durable session-log events into the message vocabulary (docs/protocols/opencode.md §4a,
// §4d). The log holds whole text parts, not token deltas (those are only on the volatile global stream),
// so a followed session shows answers per text part, as Claude transcripts do. Permission requests and
// questions are not in the log either: approve.go publishes them through the broker.
type Parser struct {
	SessionID string

	inTurn   bool
	prompted bool // the open turn has its user_prompt
	textOpen bool
	lastText string
	started  int64 // ms of the turn's start
	cost     float64
	hasCost  bool
	in, out  int64
	tools    map[string]*toolCall
	queued   map[string]string // inbox id -> text of a prompt queued behind the running turn
}

type toolCall struct {
	name    string
	input   map[string]any
	started bool
}

func NewParser(id string) *Parser {
	return &Parser{SessionID: id, tools: map[string]*toolCall{}, queued: map[string]string{}}
}

func (p *Parser) InTurn() bool { return p.inTurn }

// logData holds the data fields agentd reads, for every durable event type.
type logData struct {
	InboxID  string `json:"inboxID"`
	Delivery string `json:"delivery"` // session.inbox.delivery.changed
	Item     *struct {
		Type    string `json:"type"`
		Payload struct {
			Text string `json:"text"`
		} `json:"payload"`
		Delivery string `json:"delivery"` // steer or queue
	} `json:"item"`
	Text    string          `json:"text"`
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
	Error   json.RawMessage `json:"error"`
	Reason  string          `json:"reason"`
	Cost    *float64        `json:"cost"`
	Tokens  *struct {
		Input  int64 `json:"input"`
		Output int64 `json:"output"`
	} `json:"tokens"`
	Attempt int    `json:"attempt"`
	Message string `json:"message"`
}

// Feed returns the messages of one event.
func (p *Parser) Feed(e envelope) []event.Message {
	var d logData
	_ = json.Unmarshal(e.Data, &d)
	switch e.Type {
	case "session.inbox.enqueued":
		if d.Item == nil || d.Item.Type != "user" || strings.TrimSpace(d.Item.Payload.Text) == "" {
			return nil
		}
		if p.inTurn && d.Item.Delivery == "queue" && d.InboxID != "" {
			// Queued behind the running turn (Ctrl+X Enter in the TUI): shown when it is delivered,
			// never if it is cancelled first.
			p.queued[d.InboxID] = d.Item.Payload.Text
			return nil
		}
		return p.admit(d.Item.Payload.Text, e.Created)
	case "session.inbox.delivered":
		if text, ok := p.queued[d.InboxID]; ok {
			delete(p.queued, d.InboxID)
			return p.admit(text, e.Created)
		}
	case "session.inbox.cancelled":
		delete(p.queued, d.InboxID)
	case "session.inbox.delivery.changed":
		if text, ok := p.queued[d.InboxID]; ok && d.Delivery == "steer" && p.inTurn {
			delete(p.queued, d.InboxID)
			return p.admit(text, e.Created) // now steers the running turn
		}
	case "session.execution.started":
		if p.inTurn {
			return nil
		}
		return p.openTurn(e.Created)
	case "session.text.ended":
		if strings.TrimSpace(d.Text) == "" {
			return nil
		}
		msgs := p.ensureTurn(e.Created)
		t := d.Text
		if p.textOpen {
			t = "\n\n" + t
		}
		p.textOpen, p.lastText = true, d.Text
		return append(msgs, event.TextDelta{Text: t})
	case "session.reasoning.started":
		return append(p.ensureTurn(e.Created), p.status(event.StateThinkStart))
	case "session.reasoning.ended":
		return []event.Message{p.status(event.StateThinkEnd)}
	case "session.tool.input.started":
		if d.ID == "" {
			return nil
		}
		t := p.tool(d.ID)
		t.name = firstNonEmpty(d.Name, t.name)
		return append(p.ensureTurn(e.Created), p.startTool(d.ID, t)...)
	case "session.tool.called":
		if d.ID == "" {
			return nil
		}
		t := p.tool(d.ID)
		t.name = firstNonEmpty(d.Name, t.name)
		var in map[string]any
		if json.Unmarshal(d.Input, &in) == nil {
			t.input = in
		}
		msgs := append(p.ensureTurn(e.Created), p.startTool(d.ID, t)...)
		if t.name == "todowrite" {
			if tp, ok := todoProgress(t.input); ok {
				msgs = append(msgs, tp)
			}
		}
		return msgs
	case "session.tool.success", "session.tool.failed":
		t, ok := p.tools[d.ID]
		if !ok {
			t = &toolCall{name: firstNonEmpty(d.Name, "tool")}
		}
		delete(p.tools, d.ID)
		msgs := p.ensureTurn(e.Created)
		if !t.started {
			msgs = append(msgs, event.ToolStart{Name: t.name, ToolID: d.ID})
		}
		out := contentText(d.Content)
		if e.Type == "session.tool.failed" {
			out = strings.TrimSpace(firstNonEmpty(errorText(d.Error), "failed") + "\n" + out)
		}
		return append(msgs, event.ToolEnd{Name: t.name, ToolID: d.ID, Summary: event.Summarize(t.name, t.input),
			Detail: event.ToolDetail{Input: inputOrEmpty(t.input), Output: event.Truncate(out, maxOutput)}})
	case "session.step.ended":
		if d.Cost != nil {
			p.cost, p.hasCost = p.cost+*d.Cost, true
		}
		if d.Tokens != nil {
			p.in, p.out = p.in+d.Tokens.Input, p.out+d.Tokens.Output
		}
	case "session.step.failed":
		if msg := errorText(d.Error); msg != "" {
			return []event.Message{event.Error{Message: msg}}
		}
	case "session.retry.scheduled":
		msg := firstNonEmpty(errorText(d.Error), d.Message, "the model call failed")
		return []event.Message{event.Notification{Title: "Retrying", Message: msg}}
	case "session.compaction.ended":
		return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
	case "session.execution.succeeded":
		if !p.inTurn {
			return nil
		}
		return p.endTurn(true, p.lastText, e.Created)
	case "session.execution.failed":
		msg := firstNonEmpty(errorText(d.Error), "The turn failed")
		if !p.inTurn {
			return []event.Message{event.Error{Message: msg}}
		}
		return append([]event.Message{event.Error{Message: msg}}, p.endTurn(false, msg, e.Created)...)
	case "session.execution.interrupted":
		if !p.inTurn {
			return nil
		}
		text := "Interrupted by user"
		if d.Reason != "" && d.Reason != "user" {
			text = "Turn ended: " + d.Reason
		}
		return p.endTurn(false, text, e.Created)
	}
	return nil
}

const maxOutput = 4096

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func inputOrEmpty(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	return in
}

func (p *Parser) tool(id string) *toolCall {
	t := p.tools[id]
	if t == nil {
		t = &toolCall{}
		p.tools[id] = t
	}
	return t
}

func (p *Parser) startTool(id string, t *toolCall) []event.Message {
	if t.started || t.name == "" {
		return nil
	}
	t.started = true
	p.textOpen = false
	return []event.Message{event.ToolStart{Name: t.name, ToolID: id}}
}

// todoProgress reads the todowrite input {todos:[{content, status}]} (§4d; off by default in V2).
func todoProgress(in map[string]any) (event.TaskProgress, bool) {
	list, ok := in["todos"].([]any)
	if !ok || len(list) == 0 {
		return event.TaskProgress{}, false
	}
	tp := event.TaskProgress{Total: len(list)}
	for _, x := range list {
		m, _ := x.(map[string]any)
		status, _ := m["status"].(string)
		switch status {
		case "completed", "cancelled":
			tp.Completed++
		case "in_progress":
			if tp.Current == "" {
				tp.Current, _ = m["content"].(string)
			}
		}
	}
	return tp, true
}

// contentText joins the text parts of a tool's content [{type:"text", text}] (file parts are named).
func contentText(raw json.RawMessage) string {
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var out []string
	for _, x := range parts {
		switch {
		case x.Type == "text":
			out = append(out, x.Text)
		case x.Name != "":
			out = append(out, "["+x.Name+"]")
		}
	}
	return strings.Join(out, "\n")
}

// errorText reads an error: {type, message} or a string.
func errorText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var v struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &v) == nil {
		return firstNonEmpty(v.Message, v.Type)
	}
	return ""
}

// admit shows a prompt that reached the session: it steers the running turn when that has its prompt
// already, else it is the prompt of the turn (opened here when none runs yet).
func (p *Parser) admit(text string, at int64) []event.Message {
	prompt := event.UserPrompt{Text: text}
	if p.inTurn && p.prompted {
		return []event.Message{prompt}
	}
	var msgs []event.Message
	if !p.inTurn {
		msgs = p.openTurn(at)
	}
	p.prompted = true
	return append([]event.Message{prompt}, msgs...)
}

func (p *Parser) openTurn(at int64) []event.Message {
	p.inTurn, p.prompted, p.textOpen, p.lastText = true, false, false, ""
	p.started, p.cost, p.hasCost, p.in, p.out = at, 0, false, 0, 0
	return []event.Message{p.status(event.StateBusy)}
}

func (p *Parser) ensureTurn(at int64) []event.Message {
	if p.inTurn {
		return nil
	}
	return p.openTurn(at)
}

// EndTurn closes a turn the log will not close (the server went away mid-turn).
func (p *Parser) EndTurn() []event.Message {
	if !p.inTurn {
		return nil
	}
	return p.endTurn(false, "The opencode server is gone", 0)
}

func (p *Parser) endTurn(success bool, text string, at int64) []event.Message {
	in, out := p.in, p.out
	r := event.Result{Success: success, Text: text, SessionID: p.SessionID, Provider: Name, InputTokens: &in, OutputTokens: &out}
	if p.hasCost {
		c := p.cost
		r.CostUsd = &c
	}
	if p.started > 0 && at >= p.started {
		d := at - p.started
		r.DurationMs = &d
	}
	p.inTurn, p.prompted, p.textOpen = false, false, false
	clear(p.tools)
	return []event.Message{r, p.status(event.StateIdle)}
}

func (p *Parser) status(state string) event.Status {
	return event.Status{State: state, SessionID: p.SessionID, Provider: Name}
}

// --- follower ---

// logWait bounds one read of the durable log: follow=false is expected to end the stream after the
// log.synced marker, which is not stated (§4a), so agentd stops there itself and gives up after this.
const logWait = 5 * time.Second

// follower reads a session's durable log after the last sequence number it saw, one bounded read per
// poll. When the server has no log endpoint (it is experimental, §9 decision 4) it falls back to the
// message list, which shows finished messages only.
type follower struct {
	mu         sync.Mutex
	a          *Adapter
	id         string
	parser     *Parser
	seq        int64 // last durable sequence number seen, when hasSeq
	hasSeq     bool
	unnumbered int // events seen without a sequence number (counted from the start of the log)
	fallback   bool
	seen       map[string]bool // fallback: message ids shown
	reconciled time.Time
}

func (f *follower) Poll(ctx context.Context) ([]event.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	srv, err := f.a.serverFor(ctx, f.id)
	if err != nil {
		return f.parser.EndTurn(), nil // no server runs it any more; a later one picks the log up again
	}
	f.a.touch(srv)
	if time.Since(f.reconciled) >= reconcileEvery {
		f.reconciled = time.Now()
		f.a.reconcile(ctx, srv, f.id)
	}
	if f.fallback {
		return f.pollMessages(ctx, srv)
	}
	msgs, err := f.pollLog(ctx, srv)
	if hasStatus(err, http.StatusNotFound) {
		if _, serr := srv.session(ctx, f.id); serr != nil {
			return nil, nil // the session is gone
		}
		f.fallback = true
		f.a.log().Warn("opencode: no durable session log on this server; following finished messages only", "session", f.id)
		return f.pollMessages(ctx, srv)
	}
	return msgs, err
}

func (f *follower) pollLog(ctx context.Context, srv *server) ([]event.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, logWait)
	defer cancel()
	// after is exclusive and numbers start at 0, so the first read sends none (after=-1 is not valid).
	q := url.Values{"follow": {"false"}}
	if f.hasSeq {
		q.Set("after", strconv.FormatInt(f.seq, 10))
	}
	body, err := srv.stream(ctx, "/api/experimental/session/"+url.PathEscape(f.id)+"/log", q)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var msgs []event.Message
	n := 0
	err = readSSE(body, func(fr sseFrame) bool {
		e, ok := decodeFrame(fr)
		if !ok {
			return true
		}
		if e.Type == "log.synced" {
			return false
		}
		if s, ok := e.seq(); ok {
			if f.hasSeq && s <= f.seq {
				return true
			}
			f.seq, f.hasSeq = s, true
		} else { // no sequence number: the server replays from the start each time
			n++
			if n <= f.unnumbered {
				return true
			}
			f.unnumbered = n
		}
		msgs = append(msgs, f.parser.Feed(e)...)
		return true
	})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = nil // the stream stayed open: keep what came
	}
	return msgs, err
}

// pollMessages is the fallback: finished messages, oldest first, turned into the log events they stand
// for so one parser serves both.
func (f *follower) pollMessages(ctx context.Context, srv *server) ([]event.Message, error) {
	raws, err := srv.messages(ctx, f.id, historyFetch)
	if err != nil {
		if hasStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	var msgs []event.Message
	for i := len(raws) - 1; i >= 0; i-- {
		var m message
		if json.Unmarshal(raws[i], &m) != nil || m.ID == "" || f.seen[m.ID] {
			continue
		}
		if m.Type == "assistant" && m.Time.Completed == 0 {
			break // still being written: wait, so later messages stay in order
		}
		f.seen[m.ID] = true
		for _, e := range messageEvents(m) {
			msgs = append(msgs, f.parser.Feed(e)...)
		}
	}
	return msgs, nil
}

func synth(typ string, at int64, data any) envelope {
	b, _ := json.Marshal(data)
	return envelope{Type: typ, Created: at, Data: b}
}

// messageEvents stands a finished message in for the log events that made it (§4c).
func messageEvents(m message) []envelope {
	at := m.Time.Created
	switch m.Type {
	case "user":
		return []envelope{synth("session.inbox.enqueued", at, map[string]any{"item": map[string]any{"type": "user", "payload": map[string]any{"text": m.Text}}})}
	case "idle":
		switch m.Outcome {
		case "failed":
			return []envelope{synth("session.execution.failed", at, map[string]any{})}
		case "interrupted":
			return []envelope{synth("session.execution.interrupted", at, map[string]any{"reason": "user"})}
		}
		return []envelope{synth("session.execution.succeeded", at, map[string]any{})}
	case "assistant":
		var out []envelope
		for _, part := range m.parts() {
			switch part.Type {
			case "text":
				out = append(out, synth("session.text.ended", at, map[string]any{"text": part.Text}))
			case "tool":
				var st struct {
					Status  string          `json:"status"`
					Input   json.RawMessage `json:"input"`
					Content json.RawMessage `json:"content"`
					Error   json.RawMessage `json:"error"`
				}
				_ = json.Unmarshal(part.State, &st)
				out = append(out, synth("session.tool.input.started", at, map[string]any{"id": part.ID, "name": part.Name}),
					synth("session.tool.called", at, map[string]any{"id": part.ID, "input": st.Input}))
				switch st.Status {
				case "completed":
					out = append(out, synth("session.tool.success", at, map[string]any{"id": part.ID, "content": st.Content}))
				case "error":
					out = append(out, synth("session.tool.failed", at, map[string]any{"id": part.ID, "error": st.Error, "content": st.Content}))
				}
			}
		}
		return out
	}
	return nil
}
