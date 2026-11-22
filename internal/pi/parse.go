package pi

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/jsonl"
)

const maxOutput = 4096

var lookPath = exec.LookPath

// Parser turns session entries into the message vocabulary. A user message opens a turn; an
// assistant message that stops for any reason other than a tool call closes it.
type Parser struct {
	SessionID string

	inTurn   bool
	lastText string
	textOpen bool
	tools    map[string]toolCall
	in, out  int64
	cost     float64
	hasCost  bool
}

type toolCall struct {
	name string
	args map[string]any
}

func NewParser(id string) *Parser { return &Parser{SessionID: id, tools: map[string]toolCall{}} }

func (p *Parser) InTurn() bool { return p.inTurn }

func (p *Parser) Feed(line []byte) []event.Message {
	var e entry
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	switch e.Type {
	case "compaction":
		return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
	case "message":
	default:
		return nil
	}
	m := e.Message
	if m == nil {
		return nil
	}
	switch m.Role {
	case "user":
		var msgs []event.Message
		if p.inTurn {
			msgs = p.endTurn(true, p.lastText)
		}
		p.inTurn, p.lastText, p.textOpen = true, "", false
		p.in, p.out, p.cost, p.hasCost = 0, 0, 0, false
		return append(msgs, event.UserPrompt{Text: m.text()}, p.status(event.StateBusy))
	case "assistant":
		msgs := p.ensureTurn()
		if u := m.Usage; u != nil {
			p.in += u.Input + u.CacheRead + u.CacheWrite
			p.out += u.Output
			p.cost += u.Cost.Total
			p.hasCost = true
		}
		for _, b := range m.blocks() {
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) == "" {
					continue
				}
				t := b.Text
				if p.textOpen {
					t = "\n\n" + t
				}
				p.textOpen, p.lastText = true, b.Text
				msgs = append(msgs, event.TextDelta{Text: t})
			case "toolCall":
				p.textOpen = false
				p.tools[b.ID] = toolCall{name: b.Name, args: b.Arguments}
				msgs = append(msgs, event.ToolStart{Name: b.Name, ToolID: b.ID})
			}
		}
		switch m.StopReason {
		case "toolUse", "":
		case "error":
			msgs = append(msgs, p.endTurn(false, firstNonEmpty(m.ErrorMessage, "Error"))...)
		case "aborted":
			msgs = append(msgs, p.endTurn(false, "Interrupted by user")...)
		default: // stop, length
			msgs = append(msgs, p.endTurn(true, p.lastText)...)
		}
		return msgs
	case "toolResult":
		call := p.tools[m.ToolCallID]
		delete(p.tools, m.ToolCallID)
		name := firstNonEmpty(call.name, m.ToolName, "tool")
		return append(p.ensureTurn(), event.ToolEnd{
			Name: name, ToolID: m.ToolCallID, Summary: event.Summarize(name, call.args),
			Detail: event.ToolDetail{Input: call.args, Output: event.Truncate(m.text(), maxOutput)},
		})
	}
	return nil
}

// EndTurn closes a turn the session file will not close (the process ended mid-turn).
func (p *Parser) EndTurn() []event.Message {
	if !p.inTurn {
		return nil
	}
	return p.endTurn(true, p.lastText)
}

func (p *Parser) ensureTurn() []event.Message {
	if p.inTurn {
		return nil
	}
	p.inTurn = true
	return []event.Message{p.status(event.StateBusy)}
}

func (p *Parser) endTurn(success bool, text string) []event.Message {
	in, out := p.in, p.out
	r := event.Result{Success: success, Text: text, SessionID: p.SessionID, Provider: Name, InputTokens: &in, OutputTokens: &out}
	if p.hasCost {
		r.CostUsd = event.Ptr(p.cost)
	}
	p.inTurn, p.textOpen = false, false
	return []event.Message{r, p.status(event.StateIdle)}
}

func (p *Parser) status(state string) event.Status {
	return event.Status{State: state, SessionID: p.SessionID, Provider: Name}
}

// follower tails a pi session file. A turn still open when the process is gone is closed.
type follower struct {
	a      *Adapter
	id     string
	tail   *jsonl.Tailer
	parser *Parser
}

func (f *follower) Poll(_ context.Context) ([]event.Message, error) {
	lines, reset, err := f.tail.Next()
	if reset {
		f.parser = NewParser(f.id)
	}
	var msgs []event.Message
	for _, l := range lines {
		msgs = append(msgs, f.parser.Feed(l)...)
	}
	if f.parser.InTurn() && len(lines) == 0 {
		if s, ok, _ := f.a.Lookup(context.Background(), f.id); ok && s.PID == 0 {
			msgs = append(msgs, f.parser.EndTurn()...)
		}
	}
	return msgs, err
}
