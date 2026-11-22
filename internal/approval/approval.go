// Package approval holds the permission requests and questions that wait for the phone. Hosted
// processes (Claude's stdio permission host, pi's extension dialogs) and the hook receiver (terminal
// sessions) ask through one Broker; POST /permission-response and /question-response answer it.
//
// A request is published as a permission_request or user_question message when it opens and as a
// permission_result or question_answer when the phone answers. When it ends another way (the hook timed
// out, the terminal answered first, the turn was interrupted) the asker's context ends and a
// notification says so.
package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/provider"
)

// Kind tells a tool permission from a question (AskUserQuestion, a pi select dialog).
type Kind int

const (
	Permission Kind = iota
	Question
)

// Decisions a permission_request offers (its options' keys).
const (
	Allow       = "allow"
	AllowAlways = "allowAlways"
	Deny        = "deny"
)

const detailLen = 200 // permission_request.detail, as even-terminal

// Request is one pending permission or question.
type Request struct {
	SessionID string
	Provider  string
	Kind      Kind
	ToolName  string
	ToolUseID string
	Input     map[string]any
	// Description is a sentence about the call; Summarize(tool, input) when empty.
	Description string
	// Suggestions are the agent's "always allow" rules (Claude's permission_suggestions). allowAlways is
	// offered only when there are some.
	Suggestions json.RawMessage
	// Questions of a Question request.
	Questions []event.Question
	// Note is the notification published when the request ends without an answer from the phone.
	Note string
}

// Answer is the phone's reply.
type Answer struct {
	Decision string            // Permission: allow, allowAlways or deny
	Answers  map[string]string // Question: question text -> answer
}

// Allowed reports whether a permission answer lets the tool run.
func (a Answer) Allowed() bool { return a.Decision == Allow || a.Decision == AllowAlways }

// Options are the choices a permission request offers; their keys are what the phone sends back.
func Options(r Request) []event.Option {
	opts := []event.Option{{Text: "Allow", Key: Allow}}
	if hasSuggestions(r.Suggestions) {
		opts = append(opts, event.Option{Text: "Always allow", Key: AllowAlways})
	}
	return append(opts, event.Option{Text: "Deny", Key: Deny})
}

func hasSuggestions(raw json.RawMessage) bool {
	var list []any
	return json.Unmarshal(raw, &list) == nil && len(list) > 0
}

type pending struct {
	req Request
	ch  chan Answer // buffered: the answer never blocks the HTTP handler
}

// Broker is the set of pending requests, by session.
type Broker struct {
	sink provider.Sink

	mu      sync.Mutex
	pending map[string][]*pending
}

func NewBroker(sink provider.Sink) *Broker {
	return &Broker{sink: sink, pending: map[string][]*pending{}}
}

// Ask publishes the request and waits for the phone's answer. ok is false when ctx ends first.
func (b *Broker) Ask(ctx context.Context, req Request) (ans Answer, ok bool) {
	p := &pending{req: req, ch: make(chan Answer, 1)}
	b.mu.Lock()
	b.pending[req.SessionID] = append(b.pending[req.SessionID], p)
	b.mu.Unlock()
	b.publish(req.SessionID, requestMessage(req))

	select {
	case ans = <-p.ch:
		b.publish(req.SessionID, resultMessage(req, ans))
		return ans, true
	case <-ctx.Done():
	}
	b.remove(p)
	select {
	case ans = <-p.ch: // answered while the context ended: the answer still counts
		b.publish(req.SessionID, resultMessage(req, ans))
		return ans, true
	default:
	}
	if req.Note != "" {
		b.publish(req.SessionID, event.Notification{Title: req.ToolName, Message: req.Note})
	}
	return Answer{}, false
}

func (b *Broker) publish(id string, m event.Message) {
	if b.sink != nil {
		b.sink.Publish(id, m)
	}
}

func (b *Broker) remove(p *pending) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := slices.DeleteFunc(b.pending[p.req.SessionID], func(x *pending) bool { return x == p })
	if len(list) == 0 {
		delete(b.pending, p.req.SessionID)
	} else {
		b.pending[p.req.SessionID] = list
	}
}

// take removes and returns the oldest pending request of a kind for a session.
func (b *Broker) take(id string, kind Kind, check func(Request) error) (*pending, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, p := range b.pending[id] {
		if p.req.Kind != kind {
			continue
		}
		if err := check(p.req); err != nil {
			return nil, err
		}
		b.pending[id] = slices.Delete(b.pending[id], i, i+1)
		if len(b.pending[id]) == 0 {
			delete(b.pending, id)
		}
		return p, nil
	}
	if kind == Question {
		return nil, provider.RequestError("No question pending")
	}
	return nil, provider.RequestError("No permission pending")
}

// Permission answers the oldest pending permission of a session.
func (b *Broker) Permission(id, decision string) error {
	p, err := b.take(id, Permission, func(r Request) error {
		for _, o := range Options(r) {
			if o.Key == decision {
				return nil
			}
		}
		return provider.RequestError(fmt.Sprintf("Decision %q was not offered", decision))
	})
	if err != nil {
		return err
	}
	p.ch <- Answer{Decision: decision}
	return nil
}

// Question answers the oldest pending question of a session. answers is keyed by question text,
// header or index; the key "" (a plain-text answer) applies to every question.
func (b *Broker) Question(id string, answers map[string]string) error {
	var resolved map[string]string
	p, err := b.take(id, Question, func(r Request) error {
		var err error
		resolved, err = Resolve(r.Questions, answers)
		return err
	})
	if err != nil {
		return err
	}
	p.ch <- Answer{Answers: resolved}
	return nil
}

// Resolve maps the phone's answer keys onto the question texts the agent expects.
func Resolve(qs []event.Question, answers map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for i, q := range qs {
		for _, k := range []string{q.Question, q.Header, strconv.Itoa(i), ""} {
			if v, ok := answers[k]; ok {
				out[q.Question] = v
				break
			}
		}
		if _, ok := out[q.Question]; !ok {
			return nil, provider.RequestError(fmt.Sprintf("Missing an answer for %q", q.Question))
		}
	}
	return out, nil
}

// Pending reports whether a session waits for the phone.
func (b *Broker) Pending(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending[id]) > 0
}

func requestMessage(r Request) event.Message {
	if r.Kind == Question {
		return event.UserQuestion{Questions: r.Questions, ToolUseID: r.ToolUseID}
	}
	m := event.PermissionRequest{
		ToolName: r.ToolName, Description: r.Description, Detail: Detail(r.ToolName, r.Input),
		ToolUseID: r.ToolUseID, Options: Options(r),
	}
	if m.Description == "" {
		m.Description = event.Summarize(r.ToolName, r.Input)
	}
	if hasSuggestions(r.Suggestions) {
		m.Suggestions = r.Suggestions
	}
	return m
}

func resultMessage(r Request, a Answer) event.Message {
	if r.Kind == Question {
		return event.QuestionAnswer{Answers: a.Answers}
	}
	d := "denied"
	switch a.Decision {
	case Allow:
		d = "allowed"
	case AllowAlways:
		d = "always"
	}
	return event.PermissionResult{ToolName: r.ToolName, Summary: event.Summarize(r.ToolName, r.Input), Decision: d}
}

// Detail is the input shown under a permission request: the command, path or URL, else the input as
// JSON, cut to 200 characters.
func Detail(tool string, input map[string]any) string {
	for _, k := range []string{"command", "file_path", "path", "url", "pattern", "query"} {
		if s, ok := input[k].(string); ok && s != "" {
			return event.Truncate(strings.TrimSpace(s), detailLen)
		}
	}
	if len(input) == 0 {
		return tool
	}
	b, _ := json.Marshal(input)
	return event.Truncate(string(b), detailLen)
}

// Questions decodes AskUserQuestion's input.questions.
func Questions(input map[string]any) []event.Question {
	raw, _ := json.Marshal(input["questions"])
	var qs []event.Question
	_ = json.Unmarshal(raw, &qs)
	return qs
}

// WithAnswers is AskUserQuestion's input plus the "answers" map Claude Code reads (the same for the
// stdio permission host and the PermissionRequest hook).
func WithAnswers(input map[string]any, answers map[string]string) map[string]any {
	out := make(map[string]any, len(input)+1)
	for k, v := range input {
		out[k] = v
	}
	out["answers"] = answers
	return out
}
