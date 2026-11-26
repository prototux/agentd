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
// one request of its kind is pending: a decision must never reach a request the user did not see. So an
// answer without an id is also refused for a request that opened after another one in the session
// ended unanswered (expired, cancelled) less than a minute ago, or after one was answered a moment ago:
// a client that names no request may still show the old card, or send a tap twice.
//
// A Broker with a Policy (policy.go) answers some permission requests itself, before any of the above:
// a shell command, the policy on for its session and provider, and the command matching none of the
// built-in still-ask list is allowed at once, with no permission_request published at all (so the phone
// never sees a card for it) and a permission_result marked Auto.
package approval

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/provider"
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
	// AgentID and AgentLabel name the subagent that asks, when the request comes from one (S11).
	AgentID    string
	AgentLabel string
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
	at  time.Time   // when it was published
}

// How long after a request ends an answer without a toolUseId is refused for a newer one: a
// client may show an unanswered card until it reconnects, while a repeated tap comes at once.
const (
	unansweredGuard = time.Minute
	answeredGuard   = 2 * time.Second
)

// closed is when a session's latest request of a kind ended without an answer from the phone, and
// when the phone last answered one. Kinds are apart: a permission answer never reaches a question.
type closed struct{ unanswered, answered time.Time }

type closedKey struct {
	session string
	kind    Kind
}

// Broker is the set of pending requests, by session.
type Broker struct {
	sink provider.Sink
	now  func() time.Time // time.Now; tests move it

	// Policy is the "always allow Bash" policy (nil: off, the default, today's behaviour): set once
	// before Ask is ever called, as Receiver.Hosted and the like are.
	Policy *Policy
	// Log is where an auto-allowed call is logged; nil uses slog.Default().
	Log *slog.Logger

	mu      sync.Mutex
	pending map[string][]*pending
	closed  map[closedKey]closed
}

func NewBroker(sink provider.Sink) *Broker {
	return &Broker{sink: sink, now: time.Now, pending: map[string][]*pending{}, closed: map[closedKey]closed{}}
}

func (b *Broker) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

// autoAllowLogLen bounds the command text logged for an auto-allowed call.
const autoAllowLogLen = 120

// autoAllow answers req at once, as the policy decided: no permission_request is published (so the
// phone never sees a card for it), only the permission_result that closes it, with Auto set.
func (b *Broker) autoAllow(req Request) (Answer, bool) {
	cmd, _ := Command(req)
	b.log().Info("bash auto-allowed", "session", req.SessionID, "provider", req.Provider, "tool", req.ToolName,
		"command", event.Truncate(cmd, autoAllowLogLen))
	b.publish(req.SessionID, event.PermissionResult{
		ToolName: req.ToolName, Summary: event.Summarize(req.ToolName, req.Input), Decision: "allowed",
		ToolUseID: req.ToolUseID, Auto: true,
	})
	return Answer{Decision: Allow}, true
}

// Ask publishes the request and waits for the phone's answer. ok is false when ctx ends first, or
// when req.Timeout passes first: then ans.Decision is Expired and the caller must deny. The "always
// allow Bash" policy (Broker.Policy) may decide first instead, without reaching the phone at all.
func (b *Broker) Ask(ctx context.Context, req Request) (ans Answer, ok bool) {
	if b.Policy != nil && b.Policy.AutoAllow(req) {
		return b.autoAllow(req)
	}
	p := &pending{ch: make(chan Answer, 1)}
	b.mu.Lock()
	if req.ToolUseID == "" || b.findLocked(req.SessionID, req.ToolUseID) != nil {
		req.ToolUseID = "agentd_" + ids.Hex(8) // hook calls may carry no tool_use_id
	}
	p.req, p.at = req, b.now()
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
	if b.remove(p) {
		// answer fills the channel under the lock it removes the request with: when remove found
		// it gone, the answer is there.
		ans = <-p.ch
		b.publish(req.SessionID, resultMessage(req, ans))
		return ans, true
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

// remove takes a request that ended without an answer off the pending list and records that. It
// reports true instead when answer took the request first.
func (b *Broker) remove(p *pending) (answered bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := p.req.SessionID
	if !slices.Contains(b.pending[id], p) {
		return true
	}
	list := slices.DeleteFunc(b.pending[id], func(x *pending) bool { return x == p })
	if len(list) == 0 {
		delete(b.pending, id)
	} else {
		b.pending[id] = list
	}
	k := closedKey{id, p.req.Kind}
	c := b.closed[k]
	c.unanswered = b.now()
	b.closed[k] = c
	b.pruneLocked()
	return false
}

// pruneLocked forgets closures too old to matter, so closed does not grow with every session seen.
func (b *Broker) pruneLocked() {
	now := b.now()
	for k, c := range b.closed {
		if now.Sub(c.unanswered) > unansweredGuard && now.Sub(c.answered) > answeredGuard {
			delete(b.closed, k)
		}
	}
}

// unseenLocked reports why an answer that names no request must not go to p: p opened after
// another request of the session ended, recently enough that the answer may be meant for that one.
func (b *Broker) unseenLocked(p *pending) string {
	c, now := b.closed[closedKey{p.req.SessionID, p.req.Kind}], b.now()
	switch {
	case p.at.After(c.unanswered) && now.Sub(c.unanswered) < unansweredGuard:
		return "an earlier request ended unanswered"
	case p.at.After(c.answered) && now.Sub(c.answered) < answeredGuard:
		return "an earlier request was just answered"
	}
	return ""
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
	if reqID == "" {
		if why := b.unseenLocked(p); why != "" {
			return provider.StaleError(fmt.Sprintf("A new %s is pending and %s: name it with toolUseId %s", what, why, p.req.ToolUseID))
		}
	}
	ans, err := build(p.req)
	if err != nil {
		return err
	}
	b.pending[id] = slices.DeleteFunc(b.pending[id], func(x *pending) bool { return x == p })
	if len(b.pending[id]) == 0 {
		delete(b.pending, id)
	}
	k := closedKey{id, kind}
	c := b.closed[k]
	c.answered = b.now()
	b.closed[k] = c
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
		return event.UserQuestion{Questions: r.Questions, ToolUseID: r.ToolUseID, AgentID: r.AgentID, AgentLabel: r.AgentLabel}
	}
	m := event.PermissionRequest{
		ToolName: r.ToolName, Description: r.Description, Detail: Detail(r.ToolName, r.Input),
		ToolUseID: r.ToolUseID, Options: Options(r), AgentID: r.AgentID, AgentLabel: r.AgentLabel,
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
