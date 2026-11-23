package hermes

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

// Hosting (docs/protocols/hermes.md §3.5-§3.7). agentd hosts a session by attaching to it in the
// gateway (session.resume, or session.create for a new one): the gateway runs the agent, agentd is one
// of its viewers. The attachment brings the session's events; agentd uses only the pending prompts
// (approval.request, clarify.request, their *.settled) and the turn ends (message.complete) from them,
// the text comes from the transcript (parse.go). Frames already seen (seq at or below the last one of
// the same replay epoch) are dropped, a replay gap re-attaches. When the connection drops, agentd
// attaches again on the next one; the snapshot lists the prompts still open.

// noteClosed is the notification of a prompt that ended without the phone's answer.
const noteClosed = "Hermes closed the request (answered in another client, timed out, or the turn ended)"

// sub is agentd's attachment to one session.
type sub struct {
	gw             *gateway
	subscriptionID string
	generation     int64 // execution_generation, for interrupt and answers
	epoch          string
	lastSeq        int64
	active         time.Time
	outcome        *Outcome // of the last message.complete, until the follower takes it
}

// snapshot is the part of a session.resume / session.create answer agentd reads (CanonicalSnapshot).
type snapshot struct {
	SessionID           string          `json:"session_id"`
	SubscriptionID      string          `json:"subscription_id"`
	Running             bool            `json:"running"`
	ReplayEpoch         string          `json:"replay_epoch"`
	LastSequence        int64           `json:"last_sequence"`
	ExecutionGeneration int64           `json:"execution_generation"`
	Prompts             []pendingPrompt `json:"prompts"`
}

// pendingPrompt is a CanonicalPendingPrompt (§3.7).
type pendingPrompt struct {
	Kind                string         `json:"kind"`
	PromptID            string         `json:"prompt_id"`
	ExecutionGeneration int64          `json:"execution_generation"`
	Command             string         `json:"command"`
	Description         string         `json:"description"`
	Choices             []string       `json:"choices"`
	Edit                map[string]any `json:"edit"`
	Question            string         `json:"question"`
	MultiSelect         bool           `json:"multi_select"`
}

// decodePrompt reads a prompt from an event payload: the prompt itself, or wrapped as {prompt: …}
// (which one is not stated [N]); kind defaults to the event's.
func decodePrompt(payload json.RawMessage, kind string) (pendingPrompt, bool) {
	var p pendingPrompt
	var wrapped struct {
		Prompt *pendingPrompt `json:"prompt"`
	}
	if json.Unmarshal(payload, &wrapped) == nil && wrapped.Prompt != nil && wrapped.Prompt.PromptID != "" {
		p = *wrapped.Prompt
	} else if json.Unmarshal(payload, &p) != nil {
		return p, false
	}
	if p.Kind == "" {
		p.Kind = kind
	}
	return p, p.PromptID != ""
}

func (a *Adapter) hosts(g *gateway, id string) bool {
	if g == nil || !g.alive() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.subs[id]
	return s != nil && s.gw == g
}

// attach subscribes this connection to a session (session.resume, without the history).
func (a *Adapter) attach(ctx context.Context, g *gateway, id string) error {
	var snap snapshot
	if err := g.call(ctx, "session.resume", map[string]any{"session_id": id, "omit_messages": true}, &snap); err != nil {
		return driveError(err)
	}
	a.adopt(g, id, snap)
	return nil
}

// adopt records an attachment and asks the phone what the snapshot has pending.
func (a *Adapter) adopt(g *gateway, id string, snap snapshot) {
	a.mu.Lock()
	if a.isClosed {
		a.mu.Unlock()
		return
	}
	a.subs[id] = &sub{gw: g, subscriptionID: snap.SubscriptionID, generation: snap.ExecutionGeneration, epoch: snap.ReplayEpoch,
		lastSeq: snap.LastSequence, active: time.Now()}
	reap := !a.reaping && a.opts.IdleTimeout > 0
	if reap {
		a.reaping = true
	}
	a.mu.Unlock()
	a.forgetListing()
	if reap {
		go a.reapLoop()
	}
	for _, p := range snap.Prompts {
		if p.ExecutionGeneration == 0 {
			p.ExecutionGeneration = snap.ExecutionGeneration
		}
		a.ask(g, id, p)
	}
}

// resubscribe attaches a new connection to the sessions agentd held on the previous one.
func (a *Adapter) resubscribe(g *gateway) {
	a.mu.Lock()
	var ids []string
	for id, s := range a.subs {
		if s.gw != g {
			ids = append(ids, id)
		}
	}
	a.mu.Unlock()
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.Background(), callWait)
		err := a.attach(ctx, g, id)
		cancel()
		if err != nil {
			a.log().Warn("hermes: could not attach again", "session", id, "err", err)
			a.mu.Lock()
			if s := a.subs[id]; s != nil && s.gw != g {
				delete(a.subs, id)
			}
			a.mu.Unlock()
		}
	}
}

// gatewayGone closes the phone's cards of a lost connection (the snapshots of the next one open them
// again while they are pending).
func (a *Adapter) gatewayGone(g *gateway) {
	a.mu.Lock()
	var cancels []context.CancelFunc
	for id, as := range a.asks {
		if as.gw == g {
			cancels = append(cancels, as.cancel)
			delete(a.asks, id)
		}
	}
	a.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	a.forgetListing()
}

func (a *Adapter) onEvent(g *gateway, e eventFrame) {
	a.mu.Lock()
	s := a.subs[e.SessionID]
	if s == nil || s.gw != g {
		a.mu.Unlock()
		return
	}
	if e.Seq > 0 {
		if e.ReplayEpoch == s.epoch && e.Seq <= s.lastSeq {
			a.mu.Unlock()
			return // a replayed frame
		}
		s.epoch, s.lastSeq = e.ReplayEpoch, e.Seq
	}
	s.generation = max(s.generation, e.ExecutionGeneration)
	s.active = time.Now()
	if e.Type == "message.start" {
		s.outcome = nil
	}
	if e.Type == "message.complete" {
		o := parseOutcome(e.Payload)
		s.outcome = &o
	}
	a.mu.Unlock()
	switch e.Type {
	case "message.start", "message.complete":
		a.forgetListing() // running changed
	case "approval.request", "clarify.request":
		if p, ok := decodePrompt(e.Payload, strings.TrimSuffix(e.Type, ".request")); ok {
			if p.ExecutionGeneration == 0 {
				p.ExecutionGeneration = e.ExecutionGeneration
			}
			a.ask(g, e.SessionID, p)
		}
	case "approval.settled", "clarify.settled":
		var v struct {
			PromptID string `json:"prompt_id"`
		}
		if json.Unmarshal(e.Payload, &v) == nil {
			a.settle(v.PromptID)
		}
	case "session.replay_gap":
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), callWait)
			defer cancel()
			if err := a.attach(ctx, g, e.SessionID); err != nil {
				a.log().Warn("hermes: replay gap, could not attach again", "session", e.SessionID, "err", err)
			}
		}()
	}
}

// parseOutcome reads message.complete {status, error, usage}.
func parseOutcome(payload json.RawMessage) Outcome {
	var v struct {
		Status string `json:"status"`
		Error  any    `json:"error"`
		Usage  *struct {
			Input  *int64 `json:"input"`
			Output *int64 `json:"output"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(payload, &v)
	o := Outcome{Status: v.Status}
	switch e := v.Error.(type) {
	case string:
		o.Error = e
	case map[string]any:
		o.Error, _ = e["message"].(string)
	}
	if v.Usage != nil {
		o.Input, o.Output = v.Usage.Input, v.Usage.Output
	}
	return o
}

// takeOutcome returns how the session's last turn ended, once.
func (a *Adapter) takeOutcome(id string) Outcome {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.subs[id]
	if s == nil || s.outcome == nil {
		return Outcome{}
	}
	o := *s.outcome
	s.outcome = nil
	return o
}

// touch marks a hosted session active (it is not idle while the phone drives it).
func (a *Adapter) touch(id string, generation int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.subs[id]; s != nil {
		s.active = time.Now()
		s.generation = max(s.generation, generation)
	}
}

func (a *Adapter) generation(id string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.subs[id]; s != nil {
		return s.generation
	}
	return 0
}

// reapLoop detaches hosted sessions idle for IdleTimeout (no turn, nothing waiting for the phone).
// The last viewer leaving an idle session lets the gateway end it (§3.5).
func (a *Adapter) reapLoop() {
	every := min(max(a.opts.IdleTimeout/4, 10*time.Millisecond), time.Minute)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
		}
		g := a.current()
		if g == nil {
			continue
		}
		a.mu.Lock()
		var idle []string
		for id, s := range a.subs {
			if s.gw == g && time.Since(s.active) > a.opts.IdleTimeout {
				idle = append(idle, id)
			}
		}
		a.mu.Unlock()
		for _, id := range idle {
			ctx, cancel := context.WithTimeout(context.Background(), callWait)
			busy := a.running(ctx, g, id) || a.opts.Broker != nil && a.opts.Broker.Pending(id)
			if !busy {
				a.detach(ctx, g, id)
			}
			cancel()
		}
	}
}

func (a *Adapter) detach(ctx context.Context, g *gateway, id string) {
	a.mu.Lock()
	s := a.subs[id]
	if s == nil || s.gw != g {
		a.mu.Unlock()
		return
	}
	delete(a.subs, id)
	a.mu.Unlock()
	if err := g.call(ctx, "session.detach", map[string]any{"session_id": id, "subscription_id": s.subscriptionID}, nil); err != nil {
		a.log().Info("hermes: detach failed", "session", id, "err", err)
	}
	a.forgetListing()
}

// --- prompts on the phone (§3.7) ---

type ask struct {
	gw      *gateway
	session string
	cancel  context.CancelFunc
}

// track registers a prompt; false when it is asked already. The ask is the key for forget: a prompt
// asked again on a new connection is not forgotten by the old card's end.
func (a *Adapter) track(g *gateway, promptID, session string) (context.Context, *ask, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.isClosed || a.asks[promptID] != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	as := &ask{gw: g, session: session, cancel: cancel}
	a.asks[promptID] = as
	return ctx, as, true
}

func (a *Adapter) forget(promptID string, as *ask) {
	a.mu.Lock()
	if a.asks[promptID] == as {
		delete(a.asks, promptID)
	}
	a.mu.Unlock()
	as.cancel()
}

// settle closes the phone's card of a prompt answered elsewhere (or timed out in Hermes).
func (a *Adapter) settle(promptID string) {
	a.mu.Lock()
	as := a.asks[promptID]
	a.mu.Unlock()
	if as != nil {
		as.cancel()
	}
}

func (a *Adapter) cancelSession(session string) {
	a.mu.Lock()
	var cancels []context.CancelFunc
	for _, as := range a.asks {
		if as.session == session {
			cancels = append(cancels, as.cancel)
		}
	}
	a.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

func (a *Adapter) ask(g *gateway, session string, p pendingPrompt) {
	if a.opts.Broker == nil || p.PromptID == "" {
		return
	}
	switch p.Kind {
	case "approval":
		a.askApproval(g, session, p)
	case "clarify":
		a.askClarify(g, session, p)
	}
	// sudo and secret prompts stay in Hermes' own clients (§3.7).
}

// choiceFor maps the phone's decision onto an offered choice: allow is once, "always allow" is the
// session choice (Hermes' "always" writes a permanent allowlist entry into config.yaml, which agentd
// never chooses for the user), deny is deny. Anything not offered is a denial.
func choiceFor(decision string, offered []string) string {
	choice := "deny"
	switch decision {
	case approval.Allow:
		choice = "once"
	case approval.AllowAlways:
		choice = "session"
	}
	if len(offered) > 0 && !slices.Contains(offered, choice) {
		return "deny"
	}
	return choice
}

func (a *Adapter) askApproval(g *gateway, session string, p pendingPrompt) {
	ctx, as, ok := a.track(g, p.PromptID, session)
	if !ok {
		return
	}
	req := approval.Request{SessionID: session, Provider: Name, Kind: approval.Permission, ToolName: "terminal", ToolUseID: p.PromptID,
		Input: map[string]any{"command": p.Command}, Description: p.Description, Note: noteClosed, Timeout: a.opts.ApprovalTimeout}
	if p.Edit != nil {
		req.ToolName, req.Input = "edit", p.Edit
	}
	if slices.Contains(p.Choices, "session") {
		req.Suggestions = json.RawMessage(`["session"]`) // offers "always allow", answered as session
	}
	go func() {
		defer a.forget(p.PromptID, as)
		ans, ok := a.opts.Broker.Ask(ctx, req)
		var choice string
		switch {
		case ok:
			choice = choiceFor(ans.Decision, p.Choices)
		case ans.Decision == approval.Expired:
			choice = "deny"
		default:
			return // settled elsewhere, interrupted, or the connection is gone
		}
		a.respond(g, "approval.respond", map[string]any{"session_id": session, "execution_generation": p.ExecutionGeneration,
			"prompt_id": p.PromptID, "choice": choice})
	}()
}

// clarifyAnswer is the answer text Hermes takes: the text itself, or for a multi-select question a
// JSON array string of the chosen labels (the phone joins them with commas) (§3.7).
func clarifyAnswer(p pendingPrompt, answer string) string {
	if !p.MultiSelect {
		return answer
	}
	picked := []string{}
	if slices.Contains(p.Choices, strings.TrimSpace(answer)) { // one label that has a comma in it
		picked = append(picked, strings.TrimSpace(answer))
	} else {
		for part := range strings.SplitSeq(answer, ",") {
			if part = strings.TrimSpace(part); part != "" {
				picked = append(picked, part)
			}
		}
	}
	b, _ := json.Marshal(picked)
	return string(b)
}

func (a *Adapter) askClarify(g *gateway, session string, p pendingPrompt) {
	q := event.Question{Question: firstNonEmpty(p.Question, "Hermes has a question"), MultiSelect: p.MultiSelect, Options: []event.QuestionOption{}}
	for _, c := range p.Choices {
		q.Options = append(q.Options, event.QuestionOption{Label: c})
	}
	ctx, as, ok := a.track(g, p.PromptID, session)
	if !ok {
		return
	}
	req := approval.Request{SessionID: session, Provider: Name, Kind: approval.Question, ToolName: "clarify", ToolUseID: p.PromptID,
		Questions: []event.Question{q}, Note: noteClosed, Timeout: a.opts.ApprovalTimeout}
	go func() {
		defer a.forget(p.PromptID, as)
		ans, ok := a.opts.Broker.Ask(ctx, req)
		var answer string
		switch {
		case ok:
			answer = clarifyAnswer(p, ans.Answers[q.Question])
		case ans.Decision == approval.Expired:
			answer = "" // skipped (§3.7)
		default:
			return
		}
		a.respond(g, "clarify.respond", map[string]any{"session_id": session, "execution_generation": p.ExecutionGeneration,
			"prompt_id": p.PromptID, "answer": answer})
	}()
}

func (a *Adapter) respond(g *gateway, method string, params map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), callWait)
	defer cancel()
	var v struct {
		Status string `json:"status"`
	}
	err := g.call(ctx, method, params, &v)
	if err != nil {
		a.log().Warn("hermes: answer failed", "method", method, "session", params["session_id"], "err", err)
	}
}

// driveError maps the gateway's refusals [N: the error codes are not documented beyond names].
func driveError(err error) error {
	var re *rpcError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errGatewayGone):
		return provider.ConflictError("The connection to the Hermes gateway was lost: try again")
	case !errors.As(err, &re):
		return err
	case re.has("not_found") || re.has("not found") || re.has("unknown session"):
		return provider.ErrNotFound
	case re.Code == -32602:
		return provider.RequestError("Hermes refused the request: " + re.Message)
	case re.Code == -32601:
		return notImplemented("This Hermes gateway does not offer that call (" + re.Message + ")")
	}
	return provider.ConflictError("Hermes refused the request: " + re.Message)
}
