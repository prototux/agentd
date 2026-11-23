// Package fakehermes is a scripted stand-in for a Hermes Agent gateway, for tests: no model runs and no
// Hermes is needed. It implements the gateway as docs/protocols/hermes.md describes it (§3: the control
// socket, ticketed WebSocket attach, JSON-RPC methods and events; written from the docs and source, not
// from a captured session), so tests show that agentd and this reading of the protocol agree, not that
// Hermes does.
//
// In-process, Server listens on a loopback TCP port (the WebSocket endpoint /api/ws) and a Unix control
// socket, published as <Home>/gateway.sock, or through <Home>/gateway.sock.path (PathFile). Hidden
// keeps it unpublished until "hermes gateway attach --start" asks for it: as an executable, a test
// binary becomes that CLI when TestMain calls Main with AGENTD_FAKE=hermes; it reaches the hidden
// server through AGENTD_FAKE_HERMES_CONTROL. Its server-side WebSocket framing is written
// independently of agentd's client.
//
// Prompts pick the script:
//
//	contains "run"    an approval for "rm -rf build" (choices once, deny, session, always), then a
//	                  terminal tool row if allowed and "decision: <choice>"
//	contains "edit"   an edit approval (choices once, deny), then "decision: <choice>"
//	contains "ask"    a clarify (single choice), then "answer: <answer>"
//	contains "pick"   a multi-select clarify, then "answer: <answer>"
//	contains "sleep"  runs until interrupted (message.complete status interrupted)
//	contains "fail"   message.complete status error
//	otherwise         "echo: <prompt>"
package fakehermes

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	protocol     = "hermes-gateway-v1"
	ticketPrefix = "hermes-gateway-ticket."
)

// Call is one JSON-RPC request the fake received.
type Call struct {
	Method string
	Params map[string]any
}

// Server is the fake gateway. Set the fields before Start.
type Server struct {
	Home       string // profile home; resolve-profile must name it
	PathFile   bool   // publish through gateway.sock.path instead of gateway.sock
	Hidden     bool   // publish only on the fake-start verb (attach --start)
	ProfileID  string
	InstanceID string
	// Duplicate sends every event twice (a replayed frame), Fragment splits every message into three
	// frames and pings the client first.
	Duplicate, Fragment bool
	// RequireSubscription refuses prompt.submit, approval.respond and clarify.respond from a
	// connection not attached to the session (one reading of §7.3).
	RequireSubscription bool

	ControlPath string // where the control socket listens (set by Start)
	viaPathFile bool
	hidden      bool // Hidden, under mu once serving

	mu       sync.Mutex
	n        int
	ws       net.Listener
	ctl      net.Listener
	srv      *http.Server
	tickets  map[string]time.Time
	sessions map[string]*session
	conns    map[*conn]bool
	calls    []Call
	verbs    []string
	epoch    string
	seq      int64
	creates  map[string]string // request_id -> session id
}

type session struct {
	id, title, source, cwd string
	started, active        float64
	rows                   []map[string]any
	gen                    int // transcript generation: a compaction bumps it (cursor reset)
	external               bool
	running                bool
	execGen                int64
	subs                   map[*conn]string // subscription ids
	prompts                map[string]*prompt
	stop                   chan struct{}
}

type prompt struct {
	body  map[string]any
	reply chan string
}

func (s *Server) init() {
	if s.sessions == nil {
		s.sessions, s.conns, s.tickets, s.creates = map[string]*session{}, map[*conn]bool{}, map[string]time.Time{}, map[string]string{}
		s.ProfileID = firstNonEmpty(s.ProfileID, "profile-default")
		s.InstanceID = firstNonEmpty(s.InstanceID, "inst-"+randHex(4))
		s.epoch = randHex(4)
	}
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// Start listens and publishes (unless Hidden).
func (s *Server) Start() error {
	s.mu.Lock()
	s.init()
	s.hidden = s.Hidden
	hidden := s.hidden
	s.mu.Unlock()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.ws = ln
	s.srv = &http.Server{Handler: http.HandlerFunc(s.upgrade)}
	go func() { _ = s.srv.Serve(ln) }()
	s.viaPathFile = s.PathFile || s.Hidden
	if s.viaPathFile {
		// Short: a Unix socket path has a 108-byte limit, test directories are long.
		base, err := os.MkdirTemp("", "fh")
		if err != nil {
			return err
		}
		dir := filepath.Join(base, "hermes-gw-0123456789abcdef")
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		s.ControlPath = filepath.Join(dir, "control.sock")
	} else {
		s.ControlPath = filepath.Join(s.Home, "gateway.sock")
	}
	ctl, err := net.Listen("unix", s.ControlPath)
	if err != nil {
		return err
	}
	s.ctl = ctl
	go s.serveControl()
	if !hidden {
		return s.publish()
	}
	return nil
}

func (s *Server) publish() error {
	if !s.viaPathFile {
		return nil // listening at <home>/gateway.sock is the publication
	}
	return os.WriteFile(filepath.Join(s.Home, "gateway.sock.path"), []byte(s.ControlPath+"\n"), 0o600)
}

// Close stops listening and drops every connection.
func (s *Server) Close() {
	if s.srv != nil {
		_ = s.srv.Close()
	}
	if s.ctl != nil {
		_ = s.ctl.Close()
	}
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
	if s.viaPathFile {
		_ = os.RemoveAll(filepath.Dir(filepath.Dir(s.ControlPath)))
	}
}

// DropConnections closes every WebSocket (the gateway restarting its endpoint, sessions kept).
func (s *Server) DropConnections() {
	s.mu.Lock()
	conns := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}

// Calls returns the JSON-RPC requests received so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Verbs returns the control-socket verbs received so far.
func (s *Server) Verbs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.verbs)
}

// AddSession stores a session with transcript rows (oldest first).
func (s *Server) AddSession(id, title, cwd string, started float64, rows []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.init()
	ss := &session{id: id, title: title, source: "cli", cwd: cwd, started: started, active: started, subs: map[*conn]string{},
		prompts: map[string]*prompt{}}
	for i, r := range rows {
		r = cloneMap(r)
		if _, ok := r["row_id"]; !ok {
			r["row_id"] = i + 1
		}
		ss.rows = append(ss.rows, r)
		if ts, ok := r["timestamp"].(float64); ok && ts > ss.active {
			ss.active = ts
		}
	}
	s.sessions[id] = ss
}

// SetExternal marks a session held by another client (a terminal CLI), running or not.
func (s *Server) SetExternal(id string, held, running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil {
		ss.external, ss.running = held, running
	}
}

// AppendRow adds a transcript row (another client's turn).
func (s *Server) AppendRow(id string, r map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil {
		s.appendLocked(ss, r)
	}
}

// Compact replaces a session's rows (a compaction: cursors get reset).
func (s *Server) Compact(id string, rows []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil {
		ss.rows = nil
		ss.gen++
		for _, r := range rows {
			s.appendLocked(ss, cloneMap(r))
		}
	}
}

func (s *Server) appendLocked(ss *session, r map[string]any) {
	if _, ok := r["row_id"]; !ok {
		s.n++
		r["row_id"] = 1000 + s.n
	}
	if _, ok := r["row_kind"]; !ok {
		r["row_kind"] = "message"
	}
	if _, ok := r["timestamp"]; !ok {
		r["timestamp"] = now()
	}
	ss.rows = append(ss.rows, r)
	ss.active = now()
}

// Pending lists the open prompt ids of a session.
func (s *Server) Pending(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	if ss := s.sessions[id]; ss != nil {
		for pid := range ss.prompts {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// Answer resolves a prompt as another client would (the terminal's own panel).
func (s *Server) Answer(id, promptID, answer string) bool {
	s.mu.Lock()
	ss := s.sessions[id]
	var p *prompt
	if ss != nil {
		p = ss.prompts[promptID]
		delete(ss.prompts, promptID)
	}
	s.mu.Unlock()
	if p == nil {
		return false
	}
	p.reply <- answer
	s.emit(id, p.body["kind"].(string)+".settled", map[string]any{"prompt_id": promptID, "execution_generation": p.body["execution_generation"]})
	return true
}

// Subscribed reports how many connections are attached to a session.
func (s *Server) Subscribed(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil {
		return len(ss.subs)
	}
	return 0
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// --- control socket (§3.1) ---

func (s *Server) serveControl() {
	for {
		c, err := s.ctl.Accept()
		if err != nil {
			return
		}
		go s.control(c)
	}
}

func (s *Server) control(c net.Conn) {
	defer c.Close()
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		Protocol int            `json:"protocol"`
		ID       int            `json:"id"`
		Verb     string         `json:"verb"`
		Params   map[string]any `json:"params"`
	}
	reply := func(result any, errText string) {
		m := map[string]any{"ok": errText == "", "protocol": 1, "id": req.ID}
		if errText != "" {
			m["error"] = errText
		} else {
			m["result"] = result
		}
		b, _ := json.Marshal(m)
		_, _ = c.Write(append(b, '\n'))
	}
	if json.Unmarshal(line, &req) != nil || req.Protocol != 1 {
		reply(nil, "ValueError: bad request")
		return
	}
	s.mu.Lock()
	s.verbs = append(s.verbs, req.Verb)
	s.mu.Unlock()
	switch req.Verb {
	case "resolve-profile":
		home, _ := req.Params["home"].(string)
		want, _ := filepath.EvalSymlinks(s.Home)
		if home != want {
			reply(nil, "PermissionError: profile home mismatch")
			return
		}
		reply(map[string]any{"resolve_protocol": 1, "state": "ready", "attachable": true, "control": "self",
			"endpoint": map[string]any{"profile_id": s.ProfileID, "instance_id": s.InstanceID, "ws_url": "ws://" + s.ws.Addr().String() + "/api/ws",
				"ws_protocol": protocol, "ticket_protocol_prefix": ticketPrefix}}, "")
	case "session-ticket":
		if req.Params["profile_id"] != s.ProfileID || req.Params["instance_id"] != s.InstanceID {
			reply(nil, "PermissionError: stale runtime instance")
			return
		}
		if req.Params["purpose"] != "interactive" {
			reply(nil, "ValueError: purpose")
			return
		}
		t := randHex(32)
		s.mu.Lock()
		s.tickets[t] = time.Now().Add(30 * time.Second)
		s.mu.Unlock()
		reply(map[string]any{"ticket": t, "expires_in_seconds": 30, "profile_id": s.ProfileID, "instance_id": s.InstanceID, "runtime_protocol": 1}, "")
	case "fake-status":
		s.mu.Lock()
		hidden := s.hidden
		s.mu.Unlock()
		reply(map[string]any{"hidden": hidden}, "")
	case "fake-start":
		s.mu.Lock()
		s.hidden = false
		s.mu.Unlock()
		if err := s.publish(); err != nil {
			reply(nil, err.Error())
			return
		}
		reply(map[string]any{}, "")
	default:
		reply(nil, "ValueError: unknown verb")
	}
}

// --- WebSocket server side (RFC 6455), written apart from agentd's client ---

type conn struct {
	s      *Server
	c      net.Conn
	br     *bufio.Reader
	wmu    sync.Mutex
	once   sync.Once
	closed chan struct{}
}

func (s *Server) upgrade(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	switch {
	case r.URL.Path != "/api/ws" || r.Method != http.MethodGet:
		http.NotFound(w, r)
		return
	case r.Header.Get("Origin") != "":
		http.Error(w, "browser origins are refused", http.StatusForbidden)
		return
	case !net.ParseIP(host).IsLoopback():
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	case !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Sec-WebSocket-Key") == "":
		http.Error(w, "not a websocket request", http.StatusBadRequest)
		return
	}
	var offered []string
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for p := range strings.SplitSeq(v, ",") {
			offered = append(offered, strings.TrimSpace(p))
		}
	}
	ok := false
	if slices.Contains(offered, protocol) {
		for _, p := range offered {
			if t, found := strings.CutPrefix(p, ticketPrefix); found {
				s.mu.Lock()
				exp, valid := s.tickets[t]
				delete(s.tickets, t) // single use
				s.mu.Unlock()
				ok = valid && time.Now().Before(exp)
			}
		}
	}
	if !ok {
		http.Error(w, "ticket required", http.StatusUnauthorized)
		return
	}
	hj, okh := w.(http.Hijacker)
	if !okh {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	nc, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(sum[:]), protocol)
	_ = brw.Flush()
	c := &conn{s: s, c: nc, br: brw.Reader, closed: make(chan struct{})}
	s.mu.Lock()
	s.conns[c] = true
	s.mu.Unlock()
	if s.Fragment {
		_ = c.frame(0x9, []byte("hb"), true)
	}
	go c.loop()
}

func (c *conn) frame(op byte, payload []byte, fin bool) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 65536:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	_, err := c.c.Write(append(hdr, payload...))
	return err
}

func (c *conn) send(v any) {
	b, _ := json.Marshal(v)
	if !c.s.Fragment || len(b) < 3 {
		_ = c.frame(0x1, b, true)
		return
	}
	third := len(b) / 3
	_ = c.frame(0x1, b[:third], false)
	_ = c.frame(0x0, b[third:2*third], false)
	_ = c.frame(0x0, b[2*third:], true)
}

func (c *conn) close() {
	c.once.Do(func() {
		close(c.closed)
		_ = c.c.Close()
		c.s.mu.Lock()
		delete(c.s.conns, c)
		for _, ss := range c.s.sessions {
			delete(ss.subs, c)
		}
		c.s.mu.Unlock()
	})
}

// read returns one client message; client frames must be masked.
func (c *conn) read() ([]byte, error) {
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(c.br, h[:]); err != nil {
			return nil, err
		}
		if h[1]&0x80 == 0 {
			return nil, errors.New("unmasked client frame")
		}
		n := uint64(h[1] & 0x7f)
		if n == 126 {
			var b [2]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		} else if n == 127 {
			var b [8]byte
			if _, err := io.ReadFull(c.br, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		var mask [4]byte
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return nil, err
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(c.br, p); err != nil {
			return nil, err
		}
		for i := range p {
			p[i] ^= mask[i%4]
		}
		switch op := h[0] & 0x0f; op {
		case 0x8:
			_ = c.frame(0x8, p[:min(2, len(p))], true)
			return nil, io.EOF
		case 0x9:
			_ = c.frame(0xA, p, true)
			continue
		case 0xA:
			continue
		}
		msg = append(msg, p...)
		if h[0]&0x80 != 0 {
			return msg, nil
		}
	}
}

func (c *conn) loop() {
	defer c.close()
	for {
		b, err := c.read()
		if err != nil {
			return
		}
		var req struct {
			ID     *int64         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(b, &req) != nil || req.ID == nil {
			continue
		}
		c.s.mu.Lock()
		c.s.calls = append(c.s.calls, Call{Method: req.Method, Params: req.Params})
		c.s.mu.Unlock()
		result, rpcErr := c.s.handle(c, req.Method, req.Params)
		if rpcErr != nil {
			c.send(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "error": rpcErr})
		} else {
			c.send(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
		}
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func errf(code int, format string, a ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, a...)}
}

// --- methods (§3.2-§3.7) ---

var listKeys = []string{"scope", "limit", "workspace", "picker", "include_hidden", "query", "cursor", "title"}

func (s *Server) handle(c *conn, method string, p map[string]any) (any, *rpcError) {
	str := func(k string) string { v, _ := p[k].(string); return v }
	num := func(k string) int64 { v, _ := p[k].(float64); return int64(v) }
	switch method {
	case "runtime.describe":
		return map[string]any{"instance_id": s.InstanceID, "profile_id": s.ProfileID, "authority_epoch": 1,
			"capabilities": []string{"session-transcript-v1", "session-list-picker-v1", "session-list-cursor-v1", "event-replay-v1"},
			"session_create": map[string]any{"sources": []string{"cli", "tui", "gui", "acp", "tool", "oneshot"},
				"parameters": []string{"request_id", "source", "cwd", "model", "title", "yolo", "client"}}}, nil
	case "ping", "gateway.ping":
		return map[string]any{"pong": true}, nil
	case "session.list":
		for k := range p {
			if !slices.Contains(listKeys, k) {
				return nil, errf(-32602, "unexpected key %s", k)
			}
		}
		return s.list(p)
	case "session.transcript":
		return s.transcript(str("session_id"), str("cursor"), int(num("limit")), str("order"))
	case "session.create":
		return s.create(c, p)
	case "session.resume":
		return s.resume(c, str("session_id"))
	case "session.detach":
		s.mu.Lock()
		defer s.mu.Unlock()
		ss := s.sessions[str("session_id")]
		if ss == nil || ss.subs[c] != str("subscription_id") {
			return nil, errf(-32602, "not subscribed")
		}
		delete(ss.subs, c)
		return map[string]any{"detached": true}, nil
	case "prompt.submit":
		return s.submit(c, str("session_id"), str("text"))
	case "session.interrupt":
		s.mu.Lock()
		ss := s.sessions[str("session_id")]
		if ss == nil {
			s.mu.Unlock()
			return nil, errf(4004, "session_not_found")
		}
		if num("execution_generation") != ss.execGen {
			s.mu.Unlock()
			return nil, errf(4009, "stale_generation")
		}
		stop := ss.stop
		ss.stop = nil
		s.mu.Unlock()
		if stop != nil {
			close(stop)
		}
		return map[string]any{"interrupted": stop != nil}, nil
	case "approval.respond", "clarify.respond":
		return s.respond(c, method, p)
	}
	return nil, errf(-32601, "method not found: %s", method)
}

func (ss *session) row(picker bool) map[string]any {
	r := map[string]any{"session_id": ss.id, "id": ss.id, "title": ss.title, "source": ss.source, "started_at": ss.started,
		"message_count": len(ss.rows), "running": ss.running}
	if ss.title == "" {
		r["title"] = nil
	}
	if picker {
		r["cwd"], r["last_active_at"], r["pinned"] = ss.cwd, ss.active, false
		for _, row := range ss.rows {
			if row["role"] == "user" {
				r["preview"] = row["text"]
				break
			}
		}
	}
	return r
}

func (ss *session) live() bool { return ss.external || len(ss.subs) > 0 || ss.running }

func (s *Server) list(p map[string]any) (any, *rpcError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	picker, _ := p["picker"].(bool)
	scope, _ := p["scope"].(string)
	limit := 50
	if v, ok := p["limit"].(float64); ok {
		if v < 1 || v > 200 {
			return nil, errf(-32602, "limit out of range")
		}
		limit = int(v)
	}
	var all []*session
	for _, ss := range s.sessions {
		if scope == "live" && !ss.live() || ss.source == "tool" || ss.source == "oneshot" {
			continue
		}
		all = append(all, ss)
	}
	slices.SortFunc(all, func(a, b *session) int {
		if a.active != b.active {
			if a.active > b.active {
				return -1
			}
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	rows := []map[string]any{}
	if scope == "live" {
		for _, ss := range all {
			rows = append(rows, ss.row(picker))
		}
		return map[string]any{"scope": "live", "sessions": rows}, nil
	}
	if scope != "" && scope != "stored" {
		return nil, errf(-32602, "bad scope")
	}
	start := 0
	if c, ok := p["cursor"].(string); ok {
		start, _ = strconv.Atoi(strings.TrimPrefix(c, "c"))
	}
	end := min(start+limit, len(all))
	for _, ss := range all[min(start, len(all)):end] {
		rows = append(rows, ss.row(picker))
	}
	var next any
	if end < len(all) {
		next = "c" + strconv.Itoa(end)
	}
	return map[string]any{"scope": "stored", "sessions": rows, "next_cursor": next}, nil
}

// transcript pages oldest first; the cursor is "<generation>:<index>" and a compaction resets it.
func (s *Server) transcript(id, cursor string, limit int, order string) (any, *rpcError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	if ss == nil {
		return nil, errf(4004, "session_not_found: %s", id)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		return nil, errf(-32602, "limit out of range")
	}
	if order != "" && order != "oldest" {
		return nil, errf(-32602, "only order oldest is faked")
	}
	start, reset := 0, false
	if cursor != "" {
		g, i, ok := strings.Cut(cursor, ":")
		gen, err1 := strconv.Atoi(g)
		idx, err2 := strconv.Atoi(i)
		if !ok || err1 != nil || err2 != nil {
			return nil, errf(-32602, "bad cursor")
		}
		if gen != ss.gen {
			reset = true
		} else {
			start = min(idx, len(ss.rows))
		}
	}
	end := min(start+limit, len(ss.rows))
	rows := []map[string]any{}
	if !reset {
		rows = append(rows, ss.rows[start:end]...)
	} else {
		end = 0
	}
	return map[string]any{"session_id": id, "rows": rows, "next_cursor": fmt.Sprintf("%d:%d", ss.gen, end), "reset": reset}, nil
}

func (s *Server) snapshotLocked(ss *session, subID string) map[string]any {
	prompts := []map[string]any{}
	for _, p := range ss.prompts {
		prompts = append(prompts, p.body)
	}
	return map[string]any{"session_id": ss.id, "stored_session_id": ss.id, "messages": []any{}, "message_count": len(ss.rows),
		"running": ss.running, "authority_epoch": 1, "replay_epoch": s.epoch, "last_sequence": s.seq, "subscription_id": subID,
		"revision": 1, "execution_generation": ss.execGen, "pending": []any{}, "prompts": prompts, "info": map[string]any{}}
}

func (s *Server) create(c *conn, p map[string]any) (any, *rpcError) {
	reqID, _ := p["request_id"].(string)
	source, _ := p["source"].(string)
	cwd, _ := p["cwd"].(string)
	if reqID == "" {
		return nil, errf(-32602, "request_id is required")
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() || !filepath.IsAbs(cwd) {
		return nil, errf(-32602, "cwd must be an existing absolute directory")
	}
	if cl, ok := p["client"].(map[string]any); ok && cl["name"] == "" {
		return nil, errf(-32602, "client.name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := s.creates[reqID]; ok {
		return s.snapshotLocked(s.sessions[id], ""), nil
	}
	id := time.Now().Format("20060102_150405") + "_" + randHex(3)
	title, _ := p["title"].(string)
	ss := &session{id: id, title: title, source: firstNonEmpty(source, "cli"), cwd: cwd, started: now(), active: now(),
		subs: map[*conn]string{}, prompts: map[string]*prompt{}}
	s.sessions[id], s.creates[reqID] = ss, id
	// Not subscribed by create: the client resumes (attaches) next.
	return s.snapshotLocked(ss, ""), nil
}

func (s *Server) resume(c *conn, id string) (any, *rpcError) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	if ss == nil {
		return nil, errf(4004, "session_not_found: %s", id)
	}
	subID := ss.subs[c]
	if subID == "" {
		subID = "sub-" + randHex(4)
		ss.subs[c] = subID
	}
	return s.snapshotLocked(ss, subID), nil
}

// emit sends an event to every connection attached to the session.
func (s *Server) emit(id, typ string, payload map[string]any) {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return
	}
	s.seq++
	frame := map[string]any{"jsonrpc": "2.0", "method": "event", "params": map[string]any{"type": typ, "session_id": id, "payload": payload,
		"replay_epoch": s.epoch, "seq": s.seq, "authority_epoch": 1, "execution_generation": ss.execGen}}
	var conns []*conn
	for c := range ss.subs {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.send(frame)
		if s.Duplicate {
			c.send(frame)
		}
	}
}

func (s *Server) submit(c *conn, id, text string) (any, *rpcError) {
	s.mu.Lock()
	ss := s.sessions[id]
	switch {
	case ss == nil:
		s.mu.Unlock()
		return nil, errf(4004, "session_not_found: %s", id)
	case s.RequireSubscription && ss.subs[c] == "":
		s.mu.Unlock()
		return nil, errf(4003, "not subscribed to %s", id)
	case ss.running:
		s.mu.Unlock()
		return map[string]any{"admission_id": "adm-" + randHex(4), "status": "queued", "execution_generation": ss.execGen}, nil
	}
	ss.running = true
	ss.execGen++
	gen := ss.execGen
	ss.stop = make(chan struct{})
	stop := ss.stop
	s.appendLocked(ss, map[string]any{"role": "user", "text": text})
	s.mu.Unlock()
	go s.run(id, text, gen, stop)
	return map[string]any{"admission_id": "adm-" + randHex(4), "ref": "r1", "sequence": 1, "status": "started", "outcome": nil,
		"authority_epoch": 1, "execution_generation": gen}, nil
}

func (s *Server) respond(c *conn, method string, p map[string]any) (any, *rpcError) {
	id, _ := p["session_id"].(string)
	pid, _ := p["prompt_id"].(string)
	gen, _ := p["execution_generation"].(float64)
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return nil, errf(4004, "session_not_found")
	}
	if s.RequireSubscription && ss.subs[c] == "" {
		s.mu.Unlock()
		return nil, errf(4003, "not subscribed")
	}
	pr := ss.prompts[pid]
	if pr == nil {
		s.mu.Unlock()
		return map[string]any{"status": "already_resolved", "prompt_id": pid}, nil
	}
	if int64(gen) != ss.execGen {
		s.mu.Unlock()
		return nil, errf(4009, "stale_generation")
	}
	var answer string
	if method == "approval.respond" {
		answer, _ = p["choice"].(string)
		if !slices.Contains(pr.body["choices"].([]string), answer) {
			s.mu.Unlock()
			return nil, errf(-32602, "choice %q not offered", answer)
		}
	} else {
		var ok bool
		if answer, ok = p["answer"].(string); !ok {
			s.mu.Unlock()
			return nil, errf(-32602, "answer must be a string")
		}
	}
	delete(ss.prompts, pid)
	s.mu.Unlock()
	pr.reply <- answer
	s.emit(id, pr.body["kind"].(string)+".settled", map[string]any{"prompt_id": pid, "execution_generation": int64(gen)})
	return map[string]any{"status": "resolved", "prompt_id": pid}, nil
}

// raise opens a prompt and waits for its answer or the turn's interrupt.
func (s *Server) raise(id string, body map[string]any, stop <-chan struct{}) (string, bool) {
	pid := "prm-" + randHex(4)
	s.mu.Lock()
	ss := s.sessions[id]
	body["prompt_id"], body["execution_generation"] = pid, ss.execGen
	pr := &prompt{body: body, reply: make(chan string, 1)}
	ss.prompts[pid] = pr
	s.mu.Unlock()
	s.emit(id, body["kind"].(string)+".request", body)
	select {
	case a := <-pr.reply:
		return a, true
	case <-stop:
		s.mu.Lock()
		delete(ss.prompts, pid)
		s.mu.Unlock()
		s.emit(id, body["kind"].(string)+".settled", map[string]any{"prompt_id": pid})
		return "", false
	}
}

func (s *Server) run(id, text string, gen int64, stop <-chan struct{}) {
	s.emit(id, "message.start", map[string]any{})
	reply := "echo: " + text
	status, errText := "complete", ""
	interrupted := false
	switch {
	case strings.Contains(text, "run"):
		s.emit(id, "tool.start", map[string]any{"tool_id": "call_1", "name": "terminal", "args": map[string]any{"command": "rm -rf build"}})
		choice, ok := s.raise(id, map[string]any{"kind": "approval", "command": "rm -rf build", "description": "recursive delete",
			"choices": []string{"once", "deny", "session", "always"}, "timeout_s": 300}, stop)
		if !ok {
			interrupted = true
			break
		}
		if choice != "deny" {
			s.AppendRow(id, map[string]any{"role": "tool", "name": "terminal", "context": "rm -rf build", "args": map[string]any{"command": "rm -rf build"},
				"tool_call_id": "call_1"})
		}
		reply = "decision: " + choice
	case strings.Contains(text, "edit"):
		choice, ok := s.raise(id, map[string]any{"kind": "approval", "description": "write main.go", "edit": map[string]any{"path": "main.go"},
			"choices": []string{"once", "deny"}, "timeout_s": 300}, stop)
		if !ok {
			interrupted = true
			break
		}
		reply = "decision: " + choice
	case strings.Contains(text, "ask"), strings.Contains(text, "pick"):
		multi := strings.Contains(text, "pick")
		body := map[string]any{"kind": "clarify", "question": "Which database?", "choices": []string{"Postgres (Recommended)", "SQLite"},
			"multi_select": multi}
		answer, ok := s.raise(id, body, stop)
		if !ok {
			interrupted = true
			break
		}
		reply = "answer: " + answer
	case strings.Contains(text, "sleep"):
		<-stop
		interrupted = true
	case strings.Contains(text, "fail"):
		status, errText = "error", "model call failed"
	}
	if interrupted {
		status = "interrupted"
	} else if status == "complete" {
		s.emit(id, "message.delta", map[string]any{"text": reply})
		s.AppendRow(id, map[string]any{"role": "assistant", "text": reply})
	}
	payload := map[string]any{"status": status, "usage": map[string]any{"input": 12, "output": 5, "total": 17}}
	if status == "complete" {
		payload["text"] = reply
	}
	if errText != "" {
		payload["error"] = errText
	}
	s.emit(id, "message.complete", payload)
	s.mu.Lock()
	if ss := s.sessions[id]; ss != nil && ss.execGen == gen {
		ss.running, ss.stop = false, nil
	}
	s.mu.Unlock()
}

// --- the CLI (hermes gateway attach --json) ---

// Main runs the fake as "hermes gateway attach --json [--start] [--timeout N]" and exits. It talks to the
// fake gateway at AGENTD_FAKE_HERMES_CONTROL.
func Main() {
	args := os.Args[1:]
	if len(args) < 3 || args[0] != "gateway" || args[1] != "attach" || !slices.Contains(args, "--json") {
		fmt.Fprintln(os.Stderr, "fakehermes: only 'gateway attach --json' is implemented")
		os.Exit(2)
	}
	path := os.Getenv("AGENTD_FAKE_HERMES_CONTROL")
	home := os.Getenv("AGENTD_FAKE_HERMES_HOME")
	ctl := func(verb string, params map[string]any) (map[string]any, error) {
		c, err := net.Dial("unix", path)
		if err != nil {
			return nil, err
		}
		defer c.Close()
		b, _ := json.Marshal(map[string]any{"protocol": 1, "id": 1, "verb": verb, "params": params})
		_, _ = c.Write(append(b, '\n'))
		line, err := bufio.NewReader(c).ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		var rep struct {
			OK     bool           `json:"ok"`
			Result map[string]any `json:"result"`
			Error  string         `json:"error"`
		}
		if err := json.Unmarshal(line, &rep); err != nil {
			return nil, err
		}
		if !rep.OK {
			return nil, errors.New(rep.Error)
		}
		return rep.Result, nil
	}
	fail := func(state, reason string, code int) {
		b, _ := json.Marshal(map[string]any{"state": state, "reason_code": reason, "message": "gateway " + state + ": " + reason})
		fmt.Println(string(b))
		fmt.Fprintln(os.Stderr, "gateway "+state+": "+reason)
		os.Exit(code)
	}
	st, err := ctl("fake-status", nil)
	if err != nil {
		fail("inaccessible", "start_failed", 7)
	}
	if hidden, _ := st["hidden"].(bool); hidden {
		if !slices.Contains(args, "--start") {
			fail("stopped", "not_running", 7)
		}
		if _, err := ctl("fake-start", nil); err != nil {
			fail("inaccessible", "start_failed", 7)
		}
	}
	canon, _ := filepath.EvalSymlinks(home)
	res, err := ctl("resolve-profile", map[string]any{"home": canon})
	if err != nil {
		fail("incompatible", "profile_mismatch", 4)
	}
	ep, _ := res["endpoint"].(map[string]any)
	t, err := ctl("session-ticket", map[string]any{"profile_id": ep["profile_id"], "instance_id": ep["instance_id"], "purpose": "interactive",
		"restart_wait": "refuse"})
	if err != nil {
		fail("inaccessible", "ticket", 7)
	}
	ticket, _ := t["ticket"].(string)
	out := map[string]any{"state": "ready", "reason_code": nil, "detail": nil,
		"endpoint":        map[string]any{"profile_id": ep["profile_id"], "instance_id": ep["instance_id"], "capabilities": []string{}, "code_sha": "fake"},
		"client_code_sha": "fake", "url": ep["ws_url"], "protocol": protocol, "protocols": []string{protocol, ticketPrefix + ticket},
		"ticket": ticket, "start_context": map[string]any{"windows_service_session": false}}
	b, _ := json.Marshal(out)
	fmt.Println(string(b))
	os.Exit(0)
}
