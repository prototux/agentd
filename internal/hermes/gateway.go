package hermes

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/provider"
)

// Reaching the gateway (docs/protocols/hermes.md §3.1). Every connection needs a fresh single-use
// ticket (30 s). agentd gets one from the gateway's control socket (a Unix socket, no Python started),
// or, when that fails, from "hermes gateway attach --json", which only starts a gateway with --start
// (StartGateway). The ticket, the subprotocol list and the CLI's stdout are never logged or put into
// an error.

const (
	gatewayProtocol = "hermes-gateway-v1"
	ticketPrefix    = "hermes-gateway-ticket."
	controlProtocol = 1
	controlMaxReply = 512 << 10 // §3.1: one reply line, at most 512 KiB
	controlWait     = 5 * time.Second
	callWait        = 30 * time.Second
)

// endpoint is where and how to dial a gateway once.
type endpoint struct {
	url, protocol, prefix, ticket string
	profileID, instanceID         string
	// protocols, when set, is the CLI's ready-made subprotocol list (it holds the ticket).
	protocols []string
}

func (e endpoint) offer() []string {
	if len(e.protocols) > 0 {
		return e.protocols
	}
	return []string{e.protocol, e.prefix + e.ticket}
}

// --- control socket ---

// ownedBy reports whether this user owns the file (the contract's ownership check).
func ownedBy(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// controlCandidates lists the control sockets to try, in order: <home>/gateway.sock, then the path
// named by <home>/gateway.sock.path (a 0600 regular file; the target ends in
// hermes-gw-<hash>/control.sock in a 0700 directory). Anything not owned by this user is skipped.
func controlCandidates(home string) []string {
	var out []string
	direct := filepath.Join(home, "gateway.sock")
	if fi, err := os.Lstat(direct); err == nil && fi.Mode()&os.ModeSocket != 0 && ownedBy(fi) {
		out = append(out, direct)
	}
	pathFile := filepath.Join(home, "gateway.sock.path")
	fi, err := os.Lstat(pathFile)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 || !ownedBy(fi) {
		return out
	}
	b, err := os.ReadFile(pathFile)
	if err != nil || len(b) > 4096 {
		return out
	}
	target := strings.TrimSpace(string(b))
	dir := filepath.Dir(target)
	if !filepath.IsAbs(target) || filepath.Base(target) != "control.sock" || !strings.HasPrefix(filepath.Base(dir), "hermes-gw-") {
		return out
	}
	if di, err := os.Lstat(dir); err != nil || !di.IsDir() || di.Mode().Perm() != 0o700 || !ownedBy(di) {
		return out
	}
	if ti, err := os.Lstat(target); err == nil && ti.Mode()&os.ModeSocket != 0 && ownedBy(ti) {
		out = append(out, target)
	}
	return out
}

type controlReply struct {
	OK     bool            `json:"ok"`
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

// controlCall sends one request line and reads one reply line; each connection carries one request.
func controlCall(ctx context.Context, path string, id int, verb string, params any, out any) error {
	ctx, cancel := context.WithTimeout(ctx, controlWait)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer c.Close()
	dl, _ := ctx.Deadline()
	_ = c.SetDeadline(dl)
	line, err := json.Marshal(map[string]any{"protocol": controlProtocol, "id": id, "verb": verb, "params": params})
	if err != nil {
		return err
	}
	if _, err := c.Write(append(line, '\n')); err != nil {
		return err
	}
	r := bufio.NewReader(io.LimitReader(c, controlMaxReply+1))
	b, err := r.ReadBytes('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(b) > 0) {
		return fmt.Errorf("control socket %s: %w", verb, err)
	}
	var rep controlReply
	if err := json.Unmarshal(b, &rep); err != nil {
		return fmt.Errorf("control socket %s: unreadable reply", verb)
	}
	if !rep.OK {
		return fmt.Errorf("control socket %s: %s", verb, cmp.Or(rep.Error, "refused"))
	}
	if out != nil {
		return json.Unmarshal(rep.Result, out)
	}
	return nil
}

type resolveResult struct {
	State      string `json:"state"`
	Attachable bool   `json:"attachable"`
	Endpoint   struct {
		ProfileID    string `json:"profile_id"`
		InstanceID   string `json:"instance_id"`
		WSURL        string `json:"ws_url"`
		WSProtocol   string `json:"ws_protocol"`
		TicketPrefix string `json:"ticket_protocol_prefix"`
	} `json:"endpoint"`
}

type ticketResult struct {
	Ticket     string `json:"ticket"`
	ProfileID  string `json:"profile_id"`
	InstanceID string `json:"instance_id"`
}

// viaControl resolves the profile and mints a ticket on one control socket.
func viaControl(ctx context.Context, path, home string) (endpoint, error) {
	var res resolveResult
	if err := controlCall(ctx, path, 1, "resolve-profile", map[string]any{"home": home}, &res); err != nil {
		return endpoint{}, err
	}
	if res.State != "ready" || !res.Attachable || res.Endpoint.WSURL == "" {
		return endpoint{}, fmt.Errorf("gateway %s, not attachable", cmp.Or(res.State, "unknown"))
	}
	ep := endpoint{url: res.Endpoint.WSURL, protocol: cmp.Or(res.Endpoint.WSProtocol, gatewayProtocol),
		prefix: cmp.Or(res.Endpoint.TicketPrefix, ticketPrefix), profileID: res.Endpoint.ProfileID, instanceID: res.Endpoint.InstanceID}
	if ep.protocol != gatewayProtocol {
		return endpoint{}, fmt.Errorf("gateway speaks %q, agentd only %s", ep.protocol, gatewayProtocol)
	}
	var t ticketResult
	err := controlCall(ctx, path, 2, "session-ticket", map[string]any{"profile_id": ep.profileID, "instance_id": ep.instanceID,
		"purpose": "interactive", "restart_wait": "refuse"}, &t)
	if err != nil {
		return endpoint{}, err
	}
	if t.Ticket == "" || t.ProfileID != ep.profileID || t.InstanceID != ep.instanceID {
		return endpoint{}, errors.New("control socket session-ticket: a ticket for another gateway")
	}
	ep.ticket = t.Ticket
	return ep, nil
}

// --- the CLI: hermes gateway attach --json ---

type attachOutput struct {
	State     string   `json:"state"`
	URL       string   `json:"url"`
	Protocol  string   `json:"protocol"`
	Protocols []string `json:"protocols"`
	Ticket    string   `json:"ticket"`
	Message   string   `json:"message"`
	Endpoint  struct {
		ProfileID  string `json:"profile_id"`
		InstanceID string `json:"instance_id"`
	} `json:"endpoint"`
}

// viaCLI runs "hermes gateway attach --json" (with --start: ensure a gateway). Its stdout holds the
// ticket: it is parsed and dropped, never logged.
func (a *Adapter) viaCLI(ctx context.Context, start bool) (endpoint, error) {
	if _, err := exec.LookPath(a.opts.Bin); err != nil {
		return endpoint{}, notImplemented("Hermes is not installed here (no " + a.opts.Bin + " on PATH)")
	}
	timeout := a.opts.StartTimeout
	args := []string{"gateway", "attach", "--json", "--timeout", fmt.Sprint(int(timeout.Seconds()))}
	if start {
		args = append(args, "--start")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.opts.Bin, args...)
	cmd.Env = provider.ChildEnv(a.opts.HostEnv)
	cmd.Dir = a.opts.Home
	if _, err := os.Stat(cmd.Dir); err != nil {
		cmd.Dir = ""
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	var out attachOutput
	parseErr := json.Unmarshal(bytes.TrimSpace(lastLine(stdout.Bytes())), &out)
	stdout.Reset()
	if parseErr != nil || out.URL == "" || out.Ticket == "" {
		msg := strings.TrimSpace(out.Message)
		if msg == "" && runErr != nil {
			msg = runErr.Error()
		}
		return endpoint{}, fmt.Errorf("hermes gateway attach: %s", cmp.Or(firstLine(msg), "no gateway"))
	}
	ep := endpoint{url: out.URL, protocol: cmp.Or(out.Protocol, gatewayProtocol), prefix: ticketPrefix, ticket: out.Ticket,
		profileID: out.Endpoint.ProfileID, instanceID: out.Endpoint.InstanceID, protocols: out.Protocols}
	if ep.protocol != gatewayProtocol {
		return endpoint{}, fmt.Errorf("gateway speaks %q, agentd only %s", ep.protocol, gatewayProtocol)
	}
	return ep, nil
}

func lastLine(b []byte) []byte {
	b = bytes.TrimRight(b, "\r\n")
	if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
		return b[i+1:]
	}
	return b
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// --- JSON-RPC over the WebSocket ---

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("hermes gateway: %s (%d)", e.Message, e.Code) }

// has reports whether the error names a condition (the gateway puts codes such as stale_generation in
// the message or the data [N]).
func (e *rpcError) has(s string) bool {
	return strings.Contains(e.Message, s) || bytes.Contains(e.Data, []byte(s))
}

type rpcFrame struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcReply struct {
	result json.RawMessage
	err    *rpcError
}

// eventFrame is the params of an "event" notification (§3.5).
type eventFrame struct {
	Type                string          `json:"type"`
	SessionID           string          `json:"session_id"`
	Payload             json.RawMessage `json:"payload"`
	ReplayEpoch         string          `json:"replay_epoch"`
	Seq                 int64           `json:"seq"`
	ExecutionGeneration int64           `json:"execution_generation"`
}

// gateway is one authenticated connection to the profile's gateway.
type gateway struct {
	ws         *wsConn
	profileID  string
	instanceID string
	caps       []string
	create     []string // session.create parameters runtime.describe lists

	mu    sync.Mutex
	next  int64
	calls map[int64]chan rpcReply
	done  chan struct{}
	err   error

	events chan eventFrame
}

func newGateway(ws *wsConn, onEvent func(*gateway, eventFrame)) *gateway {
	g := &gateway{ws: ws, calls: map[int64]chan rpcReply{}, done: make(chan struct{}), events: make(chan eventFrame, 1024)}
	go g.readLoop()
	go func() { // events in order, off the reader so a handler may call the gateway
		for {
			select {
			case <-g.done:
				return
			case e := <-g.events:
				onEvent(g, e)
			}
		}
	}()
	return g
}

func (g *gateway) alive() bool {
	select {
	case <-g.done:
		return false
	default:
		return true
	}
}

func (g *gateway) close() { g.ws.Close() }

func (g *gateway) fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return
	}
	g.err = err
	close(g.done)
	g.ws.Close()
}

func (g *gateway) readLoop() {
	for {
		b, err := g.ws.ReadMessage()
		if err != nil {
			g.fail(err)
			return
		}
		var f rpcFrame
		if json.Unmarshal(b, &f) != nil {
			continue
		}
		switch {
		case f.ID != nil && f.Method != "":
			// A server-to-client request (approval, clarify, ... of the older path, §3.7): agentd never
			// advertises server_requests, so it answers that it has no such method.
			_ = g.write(map[string]any{"jsonrpc": "2.0", "id": *f.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		case f.ID != nil:
			g.mu.Lock()
			ch := g.calls[*f.ID]
			delete(g.calls, *f.ID)
			g.mu.Unlock()
			if ch != nil {
				ch <- rpcReply{result: f.Result, err: f.Error}
			}
		case f.Method == "event":
			var e eventFrame
			if json.Unmarshal(f.Params, &e) == nil && e.Type != "" {
				select {
				case g.events <- e:
				default:
					// A handler this far behind has lost events: drop the connection, the next one
					// resubscribes and gets the pending prompts from the snapshots.
					g.fail(errors.New("hermes gateway: event queue overflow"))
					return
				}
			}
		}
	}
}

func (g *gateway) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return g.ws.WriteText(b)
}

// call sends one request and decodes its result into out (nil: ignored).
func (g *gateway) call(ctx context.Context, method string, params any, out any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callWait)
		defer cancel()
	}
	ch := make(chan rpcReply, 1)
	g.mu.Lock()
	if g.err != nil {
		g.mu.Unlock()
		return errGatewayGone
	}
	g.next++
	id := g.next
	g.calls[id] = ch
	g.mu.Unlock()
	if params == nil {
		params = map[string]any{}
	}
	if err := g.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		g.fail(err)
		return errGatewayGone
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil && len(r.result) > 0 {
			return json.Unmarshal(r.result, out)
		}
		return nil
	case <-g.done:
		return errGatewayGone
	case <-ctx.Done():
		g.mu.Lock()
		delete(g.calls, id)
		g.mu.Unlock()
		return ctx.Err()
	}
}

var errGatewayGone = errors.New("the Hermes gateway connection is gone")

type describeResult struct {
	ProfileID     string   `json:"profile_id"`
	InstanceID    string   `json:"instance_id"`
	Capabilities  []string `json:"capabilities"`
	SessionCreate struct {
		Parameters []string `json:"parameters"`
	} `json:"session_create"`
}

// dial connects to an endpoint and describes the runtime (the first call, §3.1).
func dial(ctx context.Context, ep endpoint, onEvent func(*gateway, eventFrame)) (*gateway, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, err := dialWS(ctx, ep.url, ep.offer(), gatewayProtocol)
	if err != nil {
		return nil, err
	}
	g := newGateway(ws, onEvent)
	var d describeResult
	if err := g.call(ctx, "runtime.describe", nil, &d); err != nil {
		g.close()
		return nil, fmt.Errorf("runtime.describe: %w", err)
	}
	if ep.instanceID != "" && d.InstanceID != "" && d.InstanceID != ep.instanceID {
		g.close()
		return nil, errors.New("runtime.describe: another gateway instance answered")
	}
	g.profileID, g.instanceID = cmp.Or(d.ProfileID, ep.profileID), cmp.Or(d.InstanceID, ep.instanceID)
	g.caps, g.create = d.Capabilities, d.SessionCreate.Parameters
	return g, nil
}

func (g *gateway) can(capability string) bool { return slices.Contains(g.caps, capability) }
