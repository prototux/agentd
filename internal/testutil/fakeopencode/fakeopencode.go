// Package fakeopencode is a scripted stand-in for an opencode V2 server, for tests: no model runs and no
// opencode is needed. It implements the HTTP API as docs/protocols/opencode.md describes it (§2-§7;
// written from the docs and source, not from a captured session), so tests show that agentd and this
// reading of the protocol agree, not that opencode does.
//
// In-process, Server is an http.Handler (httptest). As an executable, a test binary becomes
// "opencode serve --stdio --port 0" when TestMain calls Main with AGENTD_FAKE=opencode: it serves on a
// loopback port with the password from OPENCODE_PASSWORD, prints {"url": …} on stdout and exits when
// stdin closes, as opencode's private servers do (§1). AGENTD_FAKE_OPENCODE_VERSION overrides its
// version. Prompts pick the script:
//
//	contains "run"    a shell permission request, then "decision: <decision>[ message: <message>]"
//	contains "ask"    a question form (q0 single choice, q1 multi-select), then "answer: <answer JSON>"
//	                  or "dismissed: <message>"
//	contains "sleep"  a shell tool that runs until interrupted
//	contains "fail"   a failed execution
//	contains "todo"   a todowrite call
//	otherwise         reasoning, then "echo: <prompt>"
package fakeopencode

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version is what /api/info reports unless Server.Version is set.
const Version = "2.3.2"

// Request is one API call the fake received.
type Request struct {
	Method, Path, Query string
	Body                json.RawMessage
}

// Server is the fake. Set the fields before serving.
type Server struct {
	Password string
	PID      int
	Version  string
	// PayloadOnlyLog frames the durable log as event: <type> / id: <seq> / data: <payload>, the other
	// reading of its unknown framing (§4a); by default data holds the whole event.
	PayloadOnlyLog bool
	// NoLog answers 404 for the experimental log endpoint (it may go away, §9 decision 4).
	NoLog bool
	// Heartbeat is the comment interval of /api/event (15 s).
	Heartbeat time.Duration

	mu       sync.Mutex
	n        int
	sessions map[string]*session
	order    []string // creation order
	subs     map[chan []byte][]string
	requests []Request
}

type session struct {
	info      map[string]any
	events    [][]byte // durable events, envelope JSON, seq = index (from 0, as opencode's bus.ts)
	messages  []json.RawMessage
	perms     map[string]*pending
	forms     map[string]*pending
	running   bool
	interrupt chan struct{}
	waiters   []chan struct{} // follow=true log readers
	queue     []queued        // prompts queued behind the running turn (delivery "queue")
}

type queued struct{ id, text string }

type pending struct {
	body  map[string]any // the request or form as sent
	reply chan map[string]any
}

func (s *Server) init() {
	if s.sessions == nil {
		s.sessions, s.subs = map[string]*session{}, map[chan []byte][]string{}
	}
}

func (s *Server) id(prefix string) string {
	s.n++
	return fmt.Sprintf("%s%026d", prefix, s.n)
}

func now() int64 { return time.Now().UnixMilli() }

// Requests returns the calls received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// AddSession adds a session with its durable events and messages (fixtures). info is Session.Info.
func (s *Server) AddSession(info map[string]any, events, messages []json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	id := info["id"].(string)
	ss := &session{info: info, perms: map[string]*pending{}, forms: map[string]*pending{}}
	s.sessions[id] = ss
	s.order = append(s.order, id)
	if t, ok := info["time"].(map[string]any); ok { // fixture events keep the fixture's times
		updated := t["updated"]
		defer func() { t["updated"] = updated }()
	}
	for _, e := range events {
		var env map[string]any
		_ = json.Unmarshal(e, &env)
		typ, _ := env["type"].(string)
		data, _ := json.Marshal(env["data"])
		s.durableLocked(id, typ, data)
	}
	ss.messages = append(ss.messages, messages...)
}

// Emit appends a durable event to a session, as another client's activity would.
func (s *Server) Emit(sessionID, typ string, data any) {
	b, _ := json.Marshal(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.durableLocked(sessionID, typ, b)
}

// SetBusy marks a session as running (listed by /api/session/active) without a script.
func (s *Server) SetBusy(sessionID string, busy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[sessionID]; ss != nil {
		ss.running = busy
	}
}

// SetTimes sets a session's busy and idle times (ms), as another server running it would write them.
func (s *Server) SetTimes(sessionID string, busy, idle int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[sessionID]; ss != nil {
		if t, ok := ss.info["time"].(map[string]any); ok {
			t["busy"], t["idle"] = busy, idle
		}
	}
}

// Answer replies to a pending permission or form as another client (a TUI) would: first reply wins.
func (s *Server) Answer(reqID string, reply map[string]any) bool {
	s.mu.Lock()
	p := s.takeLocked(reqID)
	s.mu.Unlock()
	if p == nil {
		return false
	}
	p.reply <- reply
	return true
}

// Pending lists the ids of the pending permissions and forms of a session.
func (s *Server) Pending(sessionID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if ss := s.sessions[sessionID]; ss != nil {
		for id := range ss.perms {
			out = append(out, id)
		}
		for id := range ss.forms {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Server) takeLocked(reqID string) *pending {
	for _, ss := range s.sessions {
		if p := ss.perms[reqID]; p != nil {
			delete(ss.perms, reqID)
			return p
		}
		if p := ss.forms[reqID]; p != nil {
			delete(ss.forms, reqID)
			return p
		}
	}
	return nil
}

// durableLocked appends a durable event and wakes follow=true readers.
func (s *Server) durableLocked(sessionID, typ string, data json.RawMessage) {
	ss := s.sessions[sessionID]
	if ss == nil {
		return
	}
	seq := len(ss.events)
	env := map[string]any{"id": s.id("evt_"), "created": now(), "type": typ, "data": data,
		"durable": map[string]any{"aggregateID": sessionID, "seq": seq, "version": 1}}
	b, _ := json.Marshal(env)
	ss.events = append(ss.events, b)
	if t, ok := ss.info["time"].(map[string]any); ok {
		t["updated"] = now()
	}
	for _, w := range ss.waiters {
		close(w)
	}
	ss.waiters = nil
	s.broadcastLocked(b, typ)
}

// volatile sends an event on the global stream only (§4b).
func (s *Server) volatile(typ string, data any) {
	b, _ := json.Marshal(map[string]any{"id": s.id("evt_"), "created": now(), "type": typ, "data": data})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broadcastLocked(b, typ)
}

func (s *Server) broadcastLocked(b []byte, typ string) {
	for ch, types := range s.subs {
		if len(types) > 0 && !slices.Contains(types, typ) {
			continue
		}
		select {
		case ch <- b:
		default: // a slow consumer loses events, as the real stream fails (§4b)
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func apiError(w http.ResponseWriter, code int, tag, msg string) {
	writeJSON(w, code, map[string]string{"_tag": tag, "message": msg})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.Password == "" {
		return true
	}
	user, pass, ok := r.BasicAuth()
	return ok && user == "opencode" && pass == s.Password
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.init()
	var body json.RawMessage
	if r.Body != nil && r.Method != http.MethodGet {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	s.requests = append(s.requests, Request{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: body})
	s.mu.Unlock()
	if !s.authorized(r) {
		apiError(w, http.StatusUnauthorized, "UnauthorizedError", "Unauthorized")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	route := r.Method + " " + r.URL.Path
	switch {
	case route == "GET /api/info":
		writeJSON(w, 200, map[string]any{"version": cmp.Or(s.Version, Version), "pid": s.pidValue(), "urls": []string{}, "paths": map[string]string{"tmp": os.TempDir()}})
	case route == "GET /api/model/default":
		writeJSON(w, 200, map[string]any{"data": map[string]any{"id": "fake-model", "providerID": "fake"}})
	case route == "GET /api/event":
		s.events(w, r)
	case route == "GET /api/session":
		s.list(w, r)
	case route == "POST /api/session":
		s.create(w, body)
	case route == "GET /api/session/active":
		s.active(w)
	case len(parts) == 5 && parts[0] == "api" && parts[1] == "experimental" && parts[2] == "session" && parts[4] == "log" && r.Method == http.MethodGet:
		s.log(w, r, parts[3])
	case len(parts) >= 3 && parts[0] == "api" && parts[1] == "session":
		s.sessionRoute(w, r, parts[2], parts[3:], body)
	default:
		apiError(w, http.StatusNotFound, "NotFoundError", "no route "+route)
	}
}

func (s *Server) pidValue() int {
	if s.PID != 0 {
		return s.PID
	}
	return os.Getpid()
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	start, _ := strconv.Atoi(q.Get("cursor"))
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []map[string]any
	for i := len(s.order) - 1; i >= 0; i-- { // newest first
		info := s.sessions[s.order[i]].info
		if q.Get("parentID") == "null" && info["parentID"] != nil {
			continue
		}
		if d := q.Get("directory"); d != "" && info["location"].(map[string]any)["directory"] != d {
			continue
		}
		all = append(all, info)
	}
	end := min(start+limit, len(all))
	page := []map[string]any{}
	if start < len(all) {
		page = all[start:end]
	}
	cursor := map[string]any{}
	if end < len(all) {
		cursor["next"] = strconv.Itoa(end)
	}
	writeJSON(w, 200, map[string]any{"data": page, "cursor": cursor})
}

func (s *Server) create(w http.ResponseWriter, body json.RawMessage) {
	var b struct {
		Location *struct {
			Directory string `json:"directory"`
		} `json:"location"`
		Model map[string]any `json:"model"`
		ID    string         `json:"id"`
	}
	_ = json.Unmarshal(body, &b)
	dir := "/server/cwd" // what the real server does without a location (§2)
	if b.Location != nil && b.Location.Directory != "" {
		dir = b.Location.Directory
	}
	s.mu.Lock()
	id := cmp.Or(b.ID, s.id("ses_"))
	info := newInfo(id, dir, "")
	if b.Model != nil {
		info["model"] = b.Model
	}
	s.mu.Unlock()
	s.AddSession(info, nil, nil)
	s.mu.Lock()
	s.durableLocked(id, "session.created", mustJSON(map[string]any{"sessionID": id}))
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"data": info})
}

func newInfo(id, dir, title string) map[string]any {
	t := now()
	info := map[string]any{"id": id, "projectID": "prj_fake", "cost": 0,
		"tokens": map[string]any{"input": 0, "output": 0, "reasoning": 0, "cache": map[string]any{"read": 0, "write": 0}},
		"time":   map[string]any{"created": t, "updated": t}, "location": map[string]any{"directory": dir}}
	if title != "" {
		info["title"] = title
	}
	return info
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func (s *Server) active(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{}
	for id, ss := range s.sessions {
		if ss.running {
			out[id] = map[string]string{"type": "running"}
		}
	}
	writeJSON(w, 200, map[string]any{"data": out})
}

func sse(w http.ResponseWriter) (http.Flusher, bool) {
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", 500)
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
	return f, true
}

// events is the global stream: data: lines only, server.connected first, heartbeat comments (§4b).
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := sse(w)
	if !ok {
		return
	}
	ch := make(chan []byte, 4096)
	s.mu.Lock()
	s.subs[ch] = r.URL.Query()["types"]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{"id": "evt_connected", "type": "server.connected", "data": map[string]any{}}))
	fl.Flush()
	hb := time.NewTicker(cmp.Or(s.Heartbeat, 15*time.Second))
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", b)
		case <-hb.C:
			fmt.Fprint(w, ": heartbeat\n\n")
		}
		fl.Flush()
	}
}

// log is the durable session log after a sequence number, then log.synced; with follow=true it goes on.
func (s *Server) log(w http.ResponseWriter, r *http.Request, id string) {
	if s.NoLog {
		apiError(w, http.StatusNotFound, "NotFoundError", "no route")
		return
	}
	// after is exclusive; without it the log starts at seq 0 (§4a).
	after, err := strconv.Atoi(r.URL.Query().Get("after"))
	if err != nil {
		after = -1
	}
	follow := r.URL.Query().Get("follow") == "true"
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		apiError(w, http.StatusNotFound, "NotFoundError", "Session not found")
		return
	}
	fl, ok := sse(w)
	if !ok {
		return
	}
	synced := false
	for {
		s.mu.Lock()
		events := slices.Clone(ss.events[min(after+1, len(ss.events)):])
		var wait chan struct{}
		if follow {
			wait = make(chan struct{})
			ss.waiters = append(ss.waiters, wait)
		}
		s.mu.Unlock()
		for _, e := range events {
			after++
			s.writeLogFrame(w, after, e)
		}
		if !synced {
			synced = true
			marker := map[string]any{"type": "log.synced", "aggregateID": id}
			if after >= 0 { // an empty log's marker has no seq
				marker["seq"] = after
			}
			if s.PayloadOnlyLog {
				delete(marker, "type")
			}
			m := mustJSON(marker)
			fmt.Fprintf(w, "event: log.synced\ndata: %s\n\n", m)
		}
		fl.Flush()
		if !follow {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wait:
		}
	}
}

func (s *Server) writeLogFrame(w http.ResponseWriter, seq int, e []byte) {
	var env struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(e, &env)
	if s.PayloadOnlyLog {
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, env.Type, env.Data)
		return
	}
	fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", seq, env.Type, e)
}

func (s *Server) sessionRoute(w http.ResponseWriter, r *http.Request, id string, rest []string, body json.RawMessage) {
	s.mu.Lock()
	ss := s.sessions[id]
	s.mu.Unlock()
	if ss == nil {
		apiError(w, http.StatusNotFound, "NotFoundError", "Session not found: "+id)
		return
	}
	route := r.Method + " " + strings.Join(rest, "/")
	switch {
	case route == "GET ":
		s.mu.Lock()
		info := ss.info
		b := mustJSON(map[string]any{"data": info})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	case route == "GET message":
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		s.mu.Lock()
		msgs := slices.Clone(ss.messages)
		s.mu.Unlock()
		slices.Reverse(msgs) // order=desc
		if limit > 0 && len(msgs) > limit {
			msgs = msgs[:limit]
		}
		writeJSON(w, 200, map[string]any{"data": msgs, "cursor": map[string]any{}})
	case route == "POST prompt":
		var b struct {
			Text     string `json:"text"`
			Delivery string `json:"delivery"`
		}
		_ = json.Unmarshal(body, &b)
		if strings.TrimSpace(b.Text) == "" {
			apiError(w, http.StatusBadRequest, "InvalidRequestError", "text is required")
			return
		}
		msgID := s.prompt(id, ss, b.Text, b.Delivery)
		writeJSON(w, 200, map[string]any{"data": map[string]any{"id": msgID, "sessionID": id, "type": "user",
			"payload": map[string]any{"text": b.Text}, "delivery": cmp.Or(b.Delivery, "steer")}})
	case len(rest) == 2 && rest[0] == "inbox" && r.Method == http.MethodDelete:
		if !s.CancelInbox(id, rest[1]) {
			apiError(w, http.StatusNotFound, "NotFoundError", "inbox item not pending: "+rest[1])
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case route == "POST interrupt":
		s.mu.Lock()
		stopped := ss.running && ss.interrupt != nil
		if stopped {
			close(ss.interrupt)
			ss.interrupt = nil
		}
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"interrupted": stopped})
	case route == "POST fork":
		s.fork(w, id, ss)
	case route == "GET permission", route == "GET form":
		s.mu.Lock()
		list := []map[string]any{}
		src := ss.perms
		if rest[0] == "form" {
			src = ss.forms
		}
		for _, p := range src {
			list = append(list, p.body)
		}
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"data": list})
	case len(rest) == 3 && rest[0] == "permission" && rest[2] == "reply" && r.Method == http.MethodPost,
		len(rest) == 3 && rest[0] == "form" && rest[2] == "reply" && r.Method == http.MethodPost:
		var reply map[string]any
		_ = json.Unmarshal(body, &reply)
		if !s.Answer(rest[1], reply) {
			code, tag := http.StatusNotFound, "NotFoundError"
			if rest[0] == "form" {
				code, tag = http.StatusConflict, "ConflictError" // a settled form (§7)
			}
			apiError(w, code, tag, "request not pending: "+rest[1])
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 2 && rest[0] == "form" && r.Method == http.MethodDelete:
		if !s.Answer(rest[1], map[string]any{"cancel": true, "message": r.URL.Query().Get("message")}) {
			apiError(w, http.StatusConflict, "ConflictError", "form not pending")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		apiError(w, http.StatusNotFound, "NotFoundError", "no route "+route)
	}
}

func (s *Server) fork(w http.ResponseWriter, id string, ss *session) {
	s.mu.Lock()
	nid := s.id("ses_")
	info := newInfo(nid, ss.info["location"].(map[string]any)["directory"].(string), "")
	info["fork"] = map[string]any{"sessionID": id}
	msgs := slices.Clone(ss.messages)
	s.mu.Unlock()
	s.AddSession(info, nil, msgs)
	s.mu.Lock()
	s.durableLocked(nid, "session.forked", mustJSON(map[string]any{"sessionID": nid, "from": id}))
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"data": info})
}

// Prompt sends a prompt to a session as another client (an opencode TUI) would. delivery is "steer" (the
// default, also for "") or "queue" (Ctrl+X Enter: waits for the running turn to end). It returns the
// inbox id.
func (s *Server) Prompt(sessionID, text, delivery string) string {
	s.mu.Lock()
	ss := s.sessions[sessionID]
	s.mu.Unlock()
	if ss == nil {
		return ""
	}
	return s.prompt(sessionID, ss, text, delivery)
}

// CancelInbox drops a queued prompt (DELETE …/inbox/{id}); false when it is not queued.
func (s *Server) CancelInbox(sessionID, inboxID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[sessionID]
	if ss == nil {
		return false
	}
	i := slices.IndexFunc(ss.queue, func(q queued) bool { return q.id == inboxID })
	if i < 0 {
		return false
	}
	ss.queue = slices.Delete(ss.queue, i, i+1)
	s.durableLocked(sessionID, "session.inbox.cancelled", mustJSON(map[string]any{"sessionID": sessionID, "inboxID": inboxID}))
	return true
}

// prompt admits the input (session.inbox.enqueued, then .delivered unless it waits in the queue) and runs
// the script unless a turn runs: then a steered input joins it, a queued one runs when it ends.
func (s *Server) prompt(id string, ss *session, text, delivery string) string {
	delivery = cmp.Or(delivery, "steer")
	s.mu.Lock()
	msgID := s.id("msg_")
	s.durableLocked(id, "session.inbox.enqueued", mustJSON(map[string]any{"sessionID": id, "inboxID": msgID,
		"item": map[string]any{"type": "user", "payload": map[string]any{"text": text}, "delivery": delivery}}))
	if ss.running && delivery == "queue" {
		ss.queue = append(ss.queue, queued{id: msgID, text: text})
		s.mu.Unlock()
		return msgID
	}
	s.deliverLocked(id, ss, msgID, text)
	if ss.running {
		s.mu.Unlock()
		return msgID
	}
	ss.running, ss.interrupt = true, make(chan struct{})
	stop := ss.interrupt
	s.mu.Unlock()
	go s.run(id, ss, text, stop)
	return msgID
}

// deliverLocked hands an inbox item to the session: session.inbox.delivered and its user message.
func (s *Server) deliverLocked(id string, ss *session, msgID, text string) {
	s.durableLocked(id, "session.inbox.delivered", mustJSON(map[string]any{"sessionID": id, "inboxID": msgID}))
	ss.messages = append(ss.messages, mustJSON(map[string]any{"type": "user", "id": msgID, "time": map[string]any{"created": now()}, "text": text}))
}

func (s *Server) emit(id, typ string, data any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.durableLocked(id, typ, mustJSON(data))
}

// ask registers a pending permission or form and announces it on the global stream.
func (s *Server) ask(id string, ss *session, kind string, body map[string]any) (map[string]any, bool, <-chan struct{}) {
	p := &pending{body: body, reply: make(chan map[string]any, 1)}
	s.mu.Lock()
	stop := ss.interrupt
	if kind == "form" {
		ss.forms[body["id"].(string)] = p
	} else {
		ss.perms[body["id"].(string)] = p
	}
	s.mu.Unlock()
	if kind == "form" {
		s.volatile("form.created", map[string]any{"form": body})
	} else {
		s.volatile("permission.asked", body)
	}
	select {
	case r := <-p.reply:
		return r, true, stop
	case <-stop:
		s.mu.Lock()
		s.takeLocked(body["id"].(string))
		s.mu.Unlock()
		return nil, false, stop
	}
}

func (s *Server) run(id string, ss *session, text string, stop <-chan struct{}) {
	s.volatile("session.status", map[string]any{"sessionID": id, "status": map[string]string{"type": "busy"}})
	s.emit(id, "session.execution.started", map[string]any{"sessionID": id})
	s.emit(id, "session.step.started", map[string]any{})
	s.mu.Lock()
	callID := s.id("call_")
	s.mu.Unlock()
	answer, outcome := "", "succeeded"
	var failure map[string]any
	tool := func(name string, input map[string]any) {
		s.emit(id, "session.tool.input.started", map[string]any{"id": callID, "name": name})
		s.emit(id, "session.tool.called", map[string]any{"id": callID, "input": input, "executed": true})
	}
	switch {
	case strings.Contains(text, "run"):
		tool("shell", map[string]any{"command": "echo hi"})
		s.mu.Lock()
		reqID := s.id("per_")
		s.mu.Unlock()
		reply, ok, _ := s.ask(id, ss, "permission", map[string]any{"id": reqID, "sessionID": id, "action": "shell",
			"resources": []string{"echo hi"}, "save": []string{"echo *"}, "metadata": map[string]any{},
			"source": map[string]any{"type": "tool", "messageID": "msg_x", "id": callID}})
		if !ok {
			outcome = "interrupted"
			break
		}
		decision, _ := reply["decision"].(string)
		s.volatile("permission.replied", map[string]any{"sessionID": id, "requestID": reqID, "reply": decision})
		if decision == "reject" {
			s.emit(id, "session.tool.failed", map[string]any{"id": callID, "error": map[string]any{"type": "PermissionRejected", "message": "rejected"}})
		} else {
			s.emit(id, "session.tool.success", map[string]any{"id": callID, "content": []any{map[string]any{"type": "text", "text": "hi"}}})
		}
		answer = "decision: " + decision
		if m, _ := reply["message"].(string); m != "" {
			answer += " message: " + m
		}
	case strings.Contains(text, "ask"):
		tool("question", map[string]any{"questions": []any{}})
		s.mu.Lock()
		formID := s.id("frm_")
		s.mu.Unlock()
		reply, ok, _ := s.ask(id, ss, "form", map[string]any{"id": formID, "sessionID": id, "title": "Questions",
			"metadata": map[string]any{"kind": "question", "tool": map[string]any{"messageID": "msg_x", "id": callID}},
			"fields": []any{
				map[string]any{"key": "q0", "type": "string", "title": "Drink", "description": "Tea or coffee?", "custom": true,
					"options": []any{map[string]any{"value": "Tea", "label": "Tea", "description": "hot"}, map[string]any{"value": "Coffee", "label": "Coffee"}}},
				map[string]any{"key": "q1", "type": "multiselect", "title": "Snacks", "description": "Which snacks?", "custom": true,
					"options": []any{map[string]any{"value": "a", "label": "Apple"}, map[string]any{"value": "b", "label": "Bread"}, map[string]any{"value": "c", "label": "Cake"}}},
			}})
		if !ok {
			outcome = "interrupted"
			break
		}
		if reply["cancel"] == true {
			s.volatile("form.cancelled", map[string]any{"id": formID, "sessionID": id})
			answer = "dismissed: " + fmt.Sprint(reply["message"])
		} else {
			s.volatile("form.replied", map[string]any{"id": formID, "sessionID": id, "answer": reply["answer"]})
			answer = "answer: " + string(mustJSON(reply["answer"]))
		}
		s.emit(id, "session.tool.success", map[string]any{"id": callID, "content": []any{map[string]any{"type": "text", "text": answer}}})
	case strings.Contains(text, "sleep"):
		tool("shell", map[string]any{"command": "sleep 600"})
		<-stop
		s.emit(id, "session.tool.failed", map[string]any{"id": callID, "error": map[string]any{"type": "Aborted", "message": "aborted"}})
		outcome = "interrupted"
	case strings.Contains(text, "fail"):
		outcome, failure = "failed", map[string]any{"type": "ProviderError", "message": "model failed"}
	case strings.Contains(text, "todo"):
		tool("todowrite", map[string]any{"todos": []any{
			map[string]any{"content": "one", "status": "completed"}, map[string]any{"content": "two", "status": "in_progress"},
			map[string]any{"content": "three", "status": "pending"}}})
		s.emit(id, "session.tool.success", map[string]any{"id": callID, "content": []any{map[string]any{"type": "text", "text": "ok"}}})
		answer = "planned"
	default:
		s.emit(id, "session.reasoning.started", map[string]any{})
		s.emit(id, "session.reasoning.ended", map[string]any{})
		answer = "echo: " + text
	}
	if answer != "" && outcome == "succeeded" {
		s.emit(id, "session.text.started", map[string]any{})
		s.emit(id, "session.text.ended", map[string]any{"text": answer})
	}
	s.emit(id, "session.step.ended", map[string]any{"finish": "stop", "cost": 0.001, "tokens": map[string]any{"input": 10, "output": 5}})
	s.mu.Lock()
	msgID := s.id("msg_")
	content := []any{}
	if answer != "" {
		content = append(content, map[string]any{"type": "text", "text": answer})
	}
	ss.messages = append(ss.messages,
		mustJSON(map[string]any{"type": "assistant", "id": msgID, "time": map[string]any{"created": now(), "completed": now()}, "content": content}),
		mustJSON(map[string]any{"type": "idle", "id": s.id("msg_"), "time": map[string]any{"created": now()}, "outcome": outcome}))
	ss.running, ss.interrupt = false, nil
	switch outcome {
	case "failed":
		s.durableLocked(id, "session.execution.failed", mustJSON(map[string]any{"error": failure}))
	case "interrupted":
		s.durableLocked(id, "session.execution.interrupted", mustJSON(map[string]any{"reason": "user"}))
	default:
		s.durableLocked(id, "session.execution.succeeded", mustJSON(map[string]any{}))
	}
	var next *queued
	if len(ss.queue) > 0 { // the first queued prompt runs next
		next = &ss.queue[0]
		ss.queue = ss.queue[1:]
		s.deliverLocked(id, ss, next.id, next.text)
		ss.running, ss.interrupt = true, make(chan struct{})
	}
	stopNext := ss.interrupt
	s.mu.Unlock()
	s.volatile("session.status", map[string]any{"sessionID": id, "status": map[string]string{"type": "idle"}})
	s.volatile("session.idle", map[string]any{"sessionID": id})
	if next != nil {
		go s.run(id, ss, next.text, stopNext)
	}
}

// Main runs the fake as "opencode serve --stdio --port 0" and exits.
func Main() {
	if len(os.Args) < 2 || os.Args[1] != "serve" || !slices.Contains(os.Args, "--stdio") {
		fmt.Fprintln(os.Stderr, "fakeopencode: only 'serve --stdio --port 0' is implemented")
		os.Exit(2)
	}
	if os.Getenv("OPENCODE_PASSWORD") == "" {
		fmt.Fprintln(os.Stderr, "fakeopencode: OPENCODE_PASSWORD is not set")
		os.Exit(2)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "fakeopencode:", err)
		os.Exit(1)
	}
	s := &Server{Password: os.Getenv("OPENCODE_PASSWORD"), Version: os.Getenv("AGENTD_FAKE_OPENCODE_VERSION")}
	go func() { _ = http.Serve(ln, s) }()
	fmt.Printf("{\"url\":\"http://%s\"}\n", ln.Addr())
	_, _ = bufio.NewReader(os.Stdin).ReadString(0) // until EOF: the ownership lease (§1)
	os.Exit(0)
}

// BasicAuth is the Authorization header value for a password, for tests that call the fake directly.
func BasicAuth(password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+password))
}
