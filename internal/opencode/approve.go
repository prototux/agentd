package opencode

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
)

// Approvals (docs/protocols/opencode.md §6, §7). Permission requests and question forms are not in the
// durable log; they come from the server's global event stream (§4b), one watcher per server, and are
// checked against the pending lists of a followed session every few seconds (missed events while the
// stream reconnects). Each one goes to the phone through the approval broker; the first reply wins on
// the server (a TUI may answer first: permission.replied / form.replied then closes the phone's card).
// Unanswered after --approval-timeout they are rejected in the sessions agentd created or prompted (S8:
// those are reported as hosted). In the other sessions of the shared service, which the owner drives from
// an opencode TUI, the card is only withdrawn: the request stays open there, as a Claude terminal
// session's dialog stays in its terminal; agentd running must not change how a TUI session behaves.

// watchTypes filters the global stream to what agentd uses (the stream has no session filter, §4b).
var watchTypes = []string{"permission.asked", "permission.replied", "form.created", "form.replied", "form.cancelled"}

const reconcileEvery = 2 * time.Second

// noteClosed is the notification of a request that ended without the phone's answer.
const noteClosed = "opencode closed the request (answered in another client, or the turn ended)"

type ask struct {
	srvKey  string
	session string
	cancel  context.CancelFunc
}

// decisionFor maps the phone's answer onto opencode's reply decisions (§6).
var decisionFor = map[string]string{approval.Allow: "once", approval.AllowAlways: "always", approval.Deny: "reject"}

// watch starts the event watcher of a server, once per server instance.
func (a *Adapter) watch(srv *server) {
	if a.opts.Broker == nil {
		return
	}
	a.mu.Lock()
	if a.closed || a.watchers[srv.key()] != nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.watchers[srv.key()] = cancel
	a.mu.Unlock()
	go a.watchLoop(ctx, srv)
}

// current reports whether srv is still a server agentd uses.
func (a *Adapter) current(srv *server) bool {
	if srv.own {
		o := a.ownServer()
		return o != nil && o.key() == srv.key()
	}
	s := a.shared(context.Background())
	return s != nil && s.key() == srv.key()
}

func (a *Adapter) watchLoop(ctx context.Context, srv *server) {
	backoff := 250 * time.Millisecond
	for ctx.Err() == nil {
		connected := a.watchOnce(ctx, srv)
		if ctx.Err() != nil {
			return
		}
		if !a.current(srv) {
			a.serverGone(srv)
			return
		}
		if connected {
			backoff = 250 * time.Millisecond
		} else {
			backoff = min(backoff*2, 30*time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

// watchOnce reads the event stream until it ends; connected is true when it delivered anything.
func (a *Adapter) watchOnce(ctx context.Context, srv *server) (connected bool) {
	body, err := srv.stream(ctx, "/api/event", url.Values{"types": watchTypes})
	if err != nil {
		return false
	}
	defer body.Close()
	_ = readSSE(body, func(f sseFrame) bool {
		e, ok := decodeFrame(f)
		if !ok {
			return true
		}
		if e.Type == "server.connected" {
			connected = true
			go a.reconcileActive(ctx, srv) // what was asked while the stream was down
			return true
		}
		connected = true
		a.onEvent(srv, e)
		return ctx.Err() == nil
	})
	return connected
}

func (a *Adapter) onEvent(srv *server, e envelope) {
	switch e.Type {
	case "permission.asked":
		var p permRequest
		if json.Unmarshal(e.Data, &p) == nil {
			a.askPermission(srv, p)
		}
	case "form.created":
		var v struct {
			Form form `json:"form"`
		}
		if json.Unmarshal(e.Data, &v) == nil {
			a.askForm(srv, v.Form)
		}
	case "permission.replied", "form.replied", "form.cancelled":
		var v struct {
			RequestID string `json:"requestID"`
			ID        string `json:"id"`
			FormID    string `json:"formID"`
		}
		if json.Unmarshal(e.Data, &v) == nil {
			a.settle(cmp.Or(v.RequestID, v.FormID, v.ID))
		}
	}
}

// reconcileActive checks the pending lists of every session the server runs now.
func (a *Adapter) reconcileActive(ctx context.Context, srv *server) {
	active, err := srv.active(ctx)
	if err != nil {
		return
	}
	for id := range active {
		a.reconcile(ctx, srv, id)
	}
}

// reconcile asks for what the session has pending and is not asked yet, and closes what agentd still
// asks that the server no longer has.
func (a *Adapter) reconcile(ctx context.Context, srv *server, session string) {
	if a.opts.Broker == nil {
		return
	}
	perms, err := srv.permissions(ctx, session)
	if err != nil {
		return
	}
	forms, err := srv.forms(ctx, session)
	if err != nil {
		return
	}
	live := map[string]bool{}
	for _, p := range perms {
		live[p.ID] = true
		a.askPermission(srv, p)
	}
	for _, f := range forms {
		live[f.ID] = true
		a.askForm(srv, f)
	}
	a.mu.Lock()
	var gone []context.CancelFunc
	for id, as := range a.asks {
		if as.session == session && as.srvKey == srv.key() && !live[id] {
			gone = append(gone, as.cancel)
		}
	}
	a.mu.Unlock()
	for _, cancel := range gone {
		cancel()
	}
}

// isDriven reports whether agentd created or prompted the session (since it started), or the session
// whose subagent it is (a child asks with its own id, §3).
func (a *Adapter) isDriven(srv *server, session string) bool {
	for i := 0; i < 8 && session != ""; i++ {
		a.mu.Lock()
		driven := a.driven[session]
		a.mu.Unlock()
		if driven {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		si, err := srv.session(ctx, session)
		cancel()
		if err != nil {
			return false
		}
		session = si.ParentID
	}
	return false
}

// track registers a request; false when it is asked already.
func (a *Adapter) track(srv *server, reqID, session string) (context.Context, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if reqID == "" || session == "" || a.asks[reqID] != nil || a.closed {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.asks[reqID] = &ask{srvKey: srv.key(), session: session, cancel: cancel}
	return ctx, true
}

func (a *Adapter) forget(reqID string) {
	a.mu.Lock()
	as := a.asks[reqID]
	delete(a.asks, reqID)
	a.mu.Unlock()
	if as != nil {
		as.cancel()
	}
}

// settle closes the phone's card of a request answered elsewhere.
func (a *Adapter) settle(reqID string) {
	a.mu.Lock()
	as := a.asks[reqID]
	a.mu.Unlock()
	if as != nil {
		as.cancel()
	}
}

// cancelSession closes every card of a session (interrupted).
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

// serverGone stops a server's watcher and closes the cards of its requests.
func (a *Adapter) serverGone(srv *server) {
	a.mu.Lock()
	if cancel := a.watchers[srv.key()]; cancel != nil {
		cancel()
		delete(a.watchers, srv.key())
	}
	var cancels []context.CancelFunc
	for _, as := range a.asks {
		if as.srvKey == srv.key() {
			cancels = append(cancels, as.cancel)
		}
	}
	a.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// permInput is what the phone shows of a permission request: the command for shell, the path for
// edits, else the resources asked for (§6).
func permInput(p permRequest) map[string]any {
	switch p.Action {
	case "shell", "bash":
		return map[string]any{"command": strings.Join(p.Resources, "\n")}
	case "edit", "write", "patch":
		path, _ := p.Metadata["filepath"].(string)
		if path == "" && len(p.Resources) > 0 {
			path = p.Resources[0]
		}
		return map[string]any{"path": path}
	}
	if len(p.Resources) > 0 {
		return map[string]any{"resources": p.Resources}
	}
	return map[string]any{}
}

func (a *Adapter) askPermission(srv *server, p permRequest) {
	if p.ID == "" || p.SessionID == "" {
		return
	}
	ctx, ok := a.track(srv, p.ID, p.SessionID)
	if !ok {
		return
	}
	req := approval.Request{SessionID: p.SessionID, Provider: Name, Kind: approval.Permission, ToolName: cmp.Or(p.Action, "permission"),
		ToolUseID: p.ID, Input: permInput(p), Description: p.Message, Note: noteClosed, Timeout: a.opts.ApprovalTimeout}
	if p.Source != nil && p.Source.ID != "" {
		req.ToolUseID = p.Source.ID // the tool call's id, as tool_start.toolId
	}
	if len(p.Save) > 0 { // what "always" would save: offer it
		req.Suggestions, _ = json.Marshal(p.Save)
	}
	go func() {
		defer a.forget(p.ID)
		ans, ok := a.opts.Broker.Ask(ctx, req)
		body := map[string]any{}
		switch {
		case ok:
			body["decision"] = cmp.Or(decisionFor[ans.Decision], "reject")
		case ans.Decision == approval.Expired && !a.isDriven(srv, p.SessionID):
			return // the owner's TUI session: left for its own client to answer
		case ans.Decision == approval.Expired:
			// With a message the model is told why and goes on (§6).
			body["decision"], body["message"] = "reject", approval.TimeoutMessage(a.opts.ApprovalTimeout)
		default:
			return // closed elsewhere
		}
		err := srv.do(context.Background(), http.MethodPost, sessionPath(p.SessionID, "permission", p.ID, "reply"), nil, body, nil)
		if err != nil && !hasStatus(err, http.StatusNotFound) { // 404: answered elsewhere first
			a.log().Warn("opencode: permission reply failed", "session", p.SessionID, "err", err)
		}
	}()
}

// formQuestions turns a question form into the phone's questions, keeping each field by question text.
func formQuestions(f form) ([]event.Question, map[string]formField) {
	fields := map[string]formField{}
	var qs []event.Question
	for _, fd := range f.Fields {
		q := event.Question{Question: cmp.Or(fd.Description, fd.Title, fd.Key), Header: fd.Title, MultiSelect: fd.Type == "multiselect",
			Options: []event.QuestionOption{}}
		for _, o := range fd.Options {
			q.Options = append(q.Options, event.QuestionOption{Label: o.Label, Description: o.Description})
		}
		fields[q.Question] = fd
		qs = append(qs, q)
	}
	return qs, fields
}

// fieldValue is the form value of the phone's answer: the chosen option's value, or the text itself
// (fields allow custom answers); multi-select fields take a list (the phone joins labels with commas).
func fieldValue(fd formField, answer string) any {
	value := func(label string) any {
		label = strings.TrimSpace(label)
		for _, o := range fd.Options {
			if o.Label == label && o.Value != nil {
				return o.Value
			}
		}
		return label
	}
	if fd.Type != "multiselect" {
		return value(answer)
	}
	for _, o := range fd.Options { // a label with a comma in it, chosen alone
		if o.Label == strings.TrimSpace(answer) {
			return []any{value(answer)}
		}
	}
	out := []any{}
	for _, part := range strings.Split(answer, ",") {
		if strings.TrimSpace(part) != "" {
			out = append(out, value(part))
		}
	}
	return out
}

func (a *Adapter) askForm(srv *server, f form) {
	if f.Metadata.Kind != "question" || f.ID == "" || f.SessionID == "" {
		return // other forms (MCP and plugin input) are left to opencode's own clients
	}
	qs, fields := formQuestions(f)
	if len(qs) == 0 {
		return
	}
	ctx, ok := a.track(srv, f.ID, f.SessionID)
	if !ok {
		return
	}
	req := approval.Request{SessionID: f.SessionID, Provider: Name, Kind: approval.Question, ToolName: "question", ToolUseID: f.ID,
		Questions: qs, Note: noteClosed, Timeout: a.opts.ApprovalTimeout}
	if f.Metadata.Tool != nil && f.Metadata.Tool.ID != "" {
		req.ToolUseID = f.Metadata.Tool.ID
	}
	go func() {
		defer a.forget(f.ID)
		ans, ok := a.opts.Broker.Ask(ctx, req)
		path := sessionPath(f.SessionID, "form", f.ID)
		var err error
		switch {
		case ok:
			answer := map[string]any{}
			for text, v := range ans.Answers {
				if fd, ok := fields[text]; ok {
					answer[fd.Key] = fieldValue(fd, v)
				}
			}
			err = srv.do(context.Background(), http.MethodPost, path+"/reply", nil, map[string]any{"answer": answer}, nil)
		case ans.Decision == approval.Expired && !a.isDriven(srv, f.SessionID):
			return // the owner's TUI session: left for its own client to answer
		case ans.Decision == approval.Expired:
			// Dismissed with a message: the model gets it and goes on (§7).
			q := url.Values{"message": {approval.TimeoutMessage(a.opts.ApprovalTimeout)}}
			err = srv.do(context.Background(), http.MethodDelete, path, q, nil, nil)
		default:
			return
		}
		if err != nil && !hasStatus(err, http.StatusNotFound) && !hasStatus(err, http.StatusConflict) { // settled elsewhere
			a.log().Warn("opencode: question reply failed", "session", f.SessionID, "err", err)
		}
	}()
}
