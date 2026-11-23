package hermes

import (
	"context"
	"encoding/json"
	"math"
	"strings"

	"github.com/prototux/agentd/internal/event"
)

// transcriptRow is one session.transcript row (StoredTranscriptRow, §3.4). Tool rows carry the call
// (name, args, an 80-character context) and no output, except for a few tools whose content is kept.
type transcriptRow struct {
	RowKind    string         `json:"row_kind"`
	Role       string         `json:"role"`
	Text       string         `json:"text"`
	Content    any            `json:"content"`
	Name       string         `json:"name"`
	Context    string         `json:"context"`
	Args       map[string]any `json:"args"`
	ToolCallID string         `json:"tool_call_id"`
	Timestamp  float64        `json:"timestamp"`
	RowID      *int64         `json:"row_id"`
	Truncated  bool           `json:"truncated"`

	raw json.RawMessage
}

func (r *transcriptRow) UnmarshalJSON(b []byte) error {
	type plain transcriptRow
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*r = transcriptRow(p)
	r.raw = append(json.RawMessage(nil), b...)
	return nil
}

type transcriptPage struct {
	Rows       []transcriptRow `json:"rows"`
	NextCursor string          `json:"next_cursor"`
	Reset      bool            `json:"reset"`
	Running    bool            `json:"running"`
}

const maxOutput = 4096

// Parser turns transcript rows into the message vocabulary. The transcript has whole rows, not
// tokens, and no turn boundaries: a user row opens a turn (closing the one before), and the follower
// closes the last one when the gateway no longer runs it.
type Parser struct {
	SessionID string

	inTurn   bool
	textOpen bool
	lastText string
	started  float64 // timestamp of the turn's first row
	last     float64 // timestamp of its latest row
}

func NewParser(id string) *Parser { return &Parser{SessionID: id} }

func (p *Parser) InTurn() bool { return p.inTurn }

func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case nil:
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Feed returns the messages of one row.
func (p *Parser) Feed(r transcriptRow) []event.Message {
	if r.RowKind == "compaction" {
		return []event.Message{event.Notification{Title: "Compacted", Message: "The conversation was compacted"}}
	}
	if r.RowKind != "" && r.RowKind != "message" {
		return nil
	}
	switch r.Role {
	case "user":
		text := strings.TrimSpace(r.Text)
		if text == "" {
			return nil
		}
		var msgs []event.Message
		if p.inTurn {
			msgs = p.EndTurn(Outcome{})
		}
		msgs = append(msgs, event.UserPrompt{Text: r.Text})
		return append(msgs, p.openTurn(r.Timestamp)...)
	case "assistant":
		if strings.TrimSpace(r.Text) == "" {
			return nil
		}
		msgs := p.ensureTurn(r.Timestamp)
		t := r.Text
		if p.textOpen {
			t = "\n\n" + t
		}
		p.textOpen, p.lastText = true, r.Text
		return append(msgs, event.TextDelta{Text: t})
	case "tool":
		name := firstNonEmpty(r.Name, "tool")
		input := r.Args
		if input == nil {
			input = map[string]any{}
		}
		summary := event.Summarize(name, input)
		if summary == "" || summary == name {
			summary = firstNonEmpty(r.Context, summary)
		}
		out := firstNonEmpty(contentText(r.Content), r.Text)
		msgs := p.ensureTurn(r.Timestamp)
		return append(msgs, event.ToolStart{Name: name, ToolID: r.ToolCallID},
			event.ToolEnd{Name: name, ToolID: r.ToolCallID, Summary: summary,
				Detail: event.ToolDetail{Input: input, Output: event.Truncate(out, maxOutput)}})
	}
	return nil // system rows and hidden scaffolding
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (p *Parser) openTurn(at float64) []event.Message {
	p.inTurn, p.textOpen, p.lastText, p.started, p.last = true, false, "", at, at
	return []event.Message{p.status(event.StateBusy)}
}

func (p *Parser) ensureTurn(at float64) []event.Message {
	if at > p.last {
		p.last = at
	}
	if p.inTurn {
		return nil
	}
	return p.openTurn(at)
}

// Outcome is how a turn ended, when a hosted subscription saw its message.complete (§3.5); the zero
// value is a turn that ended normally.
type Outcome struct {
	Status        string // complete, error, interrupted
	Error         string
	Input, Output *int64
}

// EndTurn closes the open turn.
func (p *Parser) EndTurn(o Outcome) []event.Message {
	if !p.inTurn {
		return nil
	}
	r := event.Result{Success: true, Text: p.lastText, SessionID: p.SessionID, Provider: Name, InputTokens: o.Input, OutputTokens: o.Output}
	var msgs []event.Message
	switch o.Status {
	case "error":
		r.Success, r.Text = false, firstNonEmpty(o.Error, "The turn failed")
		msgs = append(msgs, event.Error{Message: r.Text})
	case "interrupted":
		r.Success, r.Text = false, "Interrupted by user"
	}
	if p.started > 0 && p.last >= p.started {
		d := int64(math.Round((p.last - p.started) * 1000))
		r.DurationMs = &d
	}
	p.inTurn, p.textOpen = false, false
	return append(msgs, r, p.status(event.StateIdle))
}

func (p *Parser) status(state string) event.Status {
	return event.Status{State: state, SessionID: p.SessionID, Provider: Name}
}

// --- follower ---

// follower polls session.transcript with the oldest-first cursor (§3.4): read until a page is empty,
// keep the cursor, ask again next time. reset means the rows behind the cursor changed (compaction,
// rewind): it reads from the start again and skips the rows it has shown.
type follower struct {
	a      *Adapter
	id     string
	p      *Parser
	cursor string
	seen   map[int64]bool // row ids shown
	shown  int            // rows without an id shown
	skip   int            // after a reset: rows without an id still to skip
	idle   int            // polls in a row that found the open turn's session not running
}

func (f *follower) Poll(ctx context.Context) ([]event.Message, error) {
	g, err := f.a.gateway(ctx)
	if err != nil {
		// No gateway: no live session either (§1.3), so a turn left open has ended.
		return f.p.EndTurn(Outcome{}), nil
	}
	var out []event.Message
	params := map[string]any{"session_id": f.id, "limit": transcriptPg, "order": "oldest"}
	for range maxPages {
		if f.cursor != "" {
			params["cursor"] = f.cursor
		} else {
			delete(params, "cursor")
		}
		var pg transcriptPage
		if err := g.call(ctx, "session.transcript", params, &pg); err != nil {
			return out, err
		}
		if pg.Reset && f.cursor != "" {
			out = append(out, event.Notification{Title: "Hermes", Message: "The transcript changed (compaction or rewind): reading it again"})
			f.cursor, f.skip = "", f.shown
			continue
		}
		for _, r := range pg.Rows {
			if r.RowID != nil {
				if f.seen[*r.RowID] {
					continue
				}
				f.seen[*r.RowID] = true
			} else if f.skip > 0 {
				f.skip--
				continue
			} else {
				f.shown++
			}
			out = append(out, f.p.Feed(r)...)
		}
		if pg.NextCursor != "" {
			f.cursor = pg.NextCursor
		}
		if len(pg.Rows) == 0 || pg.NextCursor == "" {
			break
		}
	}
	f.skip = 0
	// The turn ends when the gateway stops running it: seen twice, so a turn whose user row is
	// written a moment before the session shows as running is not closed early.
	if !f.p.InTurn() || f.a.running(ctx, g, f.id) {
		f.idle = 0
	} else if f.idle++; f.idle >= 2 {
		f.idle = 0
		out = append(out, f.p.EndTurn(f.a.takeOutcome(f.id))...)
	}
	return out, nil
}
