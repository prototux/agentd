// Package approval holds the permission requests and questions that wait for the phone. Hosted
// processes (Claude's stdio permission host, pi's extension dialogs) and the hook receiver (terminal
// sessions) ask through one Broker; POST /permission-response and /question-response answer it.
//
// A request is published as a permission_request or user_question message when it opens and as a
// permission_result or question_answer when the phone answers. When it ends another way (the hook timed
// out, the terminal answered first, the turn was interrupted) the asker's context ends, a closing
// message (permission_result with decision "expired", or a question_answer without answers) tells
// clients to drop the request, and a notification says why.
//
// Every request has an id, its toolUseId (the agent's tool_use_id, or one agentd makes up when the
// agent sends none). An answer names it, or, from a client that sends no id, applies only when exactly
// one request of its kind is pending: a decision must never reach a request the user did not see.
package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/ids"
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

// Expired is the permission_result decision of a request that ended without an answer from the phone
// (an agentd extension to allowed|always|denied).
const Expired = "expired"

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
	// Timeout ends the request when the phone has not answered in this long (0: never): Ask then
	// returns ok false with Decision Expired, and the asker denies the call (S8, hosted sessions).
	Timeout time.Duration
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
	req Request     // req.ToolUseID is the request id, unique among the session's pending requests
	ch  chan Answer // buffered (1), filled under Broker.mu by the one take that removed the request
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

// Ask publishes the request and waits for the phone's answer. ok is false when ctx ends first, or
// when req.Timeout passes first: then ans.Decision is Expired and the caller must deny.
func (b *Broker) Ask(ctx context.Context, req Request) (ans Answer, ok bool) {
	p := &pending{ch: make(chan Answer, 1)}
	b.mu.Lock()
	if req.ToolUseID == "" || b.findLocked(req.SessionID, req.ToolUseID) != nil {
		req.ToolUseID = "agentd_" + ids.Hex(8) // hook calls may carry no tool_use_id
	}
	p.req = req
	b.pending[req.SessionID] = append(b.pending[req.SessionID], p)
	b.mu.Unlock()
	b.publish(req.SessionID, requestMessage(req))

	var expire <-chan time.Time
	if req.Timeout > 0 {
		t := time.NewTimer(req.Timeout)
		defer t.Stop()
		expire = t.C
	}
	timedOut := false
	select {
	case ans = <-p.ch:
		b.publish(req.SessionID, resultMessage(req, ans))
		return ans, true
	case <-ctx.Done():
	case <-expire:
		timedOut = true
	}
	b.remove(p)
	// take fills the channel under the lock it removes the request with: after remove, either the
	// answer is there or no answer will come.
	select {
	case ans = <-p.ch:
		b.publish(req.SessionID, resultMessage(req, ans))
		return ans, true
	default:
	}
	b.publish(req.SessionID, expiredMessage(req))
	note := req.Note
	if timedOut {
		note = TimeoutMessage(req.Timeout)
	}
	if note != "" {
		b.publish(req.SessionID, event.Notification{Title: req.ToolName, Message: note})
	}
	if timedOut {
		return Answer{Decision: Expired}, false
	}
	return Answer{}, false
}

// TimeoutMessage says why a request was denied after Request.Timeout: it is the notification and the
// reason the agent gets.
func TimeoutMessage(d time.Duration) string {
	return "The phone did not answer within " + shortDuration(d) + ", so the request was denied"
}

// shortDuration prints 30m and 1h instead of 30m0s and 1h0m0s.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func (b *Broker) findLocked(session, reqID string) *pending {
	for _, p := range b.pending[session] {
		if p.req.ToolUseID == reqID {
			return p
		}
	}
	return nil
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

// answer removes the pending request reqID of a kind (or, when reqID is empty, the only one) and
// hands it the answer that build makes from it.
func (b *Broker) answer(id, reqID string, kind Kind, build func(Request) (Answer, error)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var match []*pending
	for _, p := range b.pending[id] {
		if p.req.Kind == kind && (reqID == "" || p.req.ToolUseID == reqID) {
			match = append(match, p)
		}
	}
	what := "permission"
	if kind == Question {
		what = "question"
	}
	switch {
	case len(match) == 0 && reqID != "":
		return provider.StaleError(fmt.Sprintf("The %s %s is no longer pending", what, reqID))
	case len(match) == 0 && kind == Question:
		return provider.RequestError("No question pending")
	case len(match) == 0:
		return provider.RequestError("No permission pending")
	case len(match) > 1:
		return provider.StaleError(fmt.Sprintf("%d %s requests are pending: name one with toolUseId", len(match), what))
	}
	p := match[0]
	ans, err := build(p.req)
	if err != nil {
		return err
	}
	b.pending[id] = slices.DeleteFunc(b.pending[id], func(x *pending) bool { return x == p })
	if len(b.pending[id]) == 0 {
		delete(b.pending, id)
	}
	p.ch <- ans // buffered and filled once: never blocks
	return nil
}

// Permission answers a pending permission of a session: the request reqID (its toolUseId), or, when
// reqID is empty, the only pending one.
func (b *Broker) Permission(id, reqID, decision string) error {
	return b.answer(id, reqID, Permission, func(r Request) (Answer, error) {
		for _, o := range Options(r) {
			if o.Key == decision {
				return Answer{Decision: decision}, nil
			}
		}
		return Answer{}, provider.RequestError(fmt.Sprintf("Decision %q was not offered", decision))
	})
}

// Question answers a pending question of a session, chosen like Permission. answers is keyed by
// question text, header or index; the key "" (a plain-text answer) applies to every question.
func (b *Broker) Question(id, reqID string, answers map[string]string) error {
	return b.answer(id, reqID, Question, func(r Request) (Answer, error) {
		resolved, err := Resolve(r.Questions, answers)
		return Answer{Answers: resolved}, err
	})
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
		return event.QuestionAnswer{Answers: a.Answers, ToolUseID: r.ToolUseID}
	}
	d := "denied"
	switch a.Decision {
	case Allow:
		d = "allowed"
	case AllowAlways:
		d = "always"
	}
	return event.PermissionResult{ToolName: r.ToolName, Summary: event.Summarize(r.ToolName, r.Input), Decision: d, ToolUseID: r.ToolUseID}
}

// expiredMessage closes a request that ended without a phone answer, so clients drop its card.
func expiredMessage(r Request) event.Message {
	if r.Kind == Question {
		return event.QuestionAnswer{Answers: map[string]string{}, ToolUseID: r.ToolUseID}
	}
	return event.PermissionResult{ToolName: r.ToolName, Summary: event.Summarize(r.ToolName, r.Input), Decision: Expired, ToolUseID: r.ToolUseID}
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
