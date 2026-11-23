package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

// A hosted Codex session is agentd's own "codex app-server" child over stdio (docs/protocols/codex.md
// §7), one per thread: initialize, thread/start | thread/resume | thread/fork, then turn/start per
// prompt and turn/interrupt. Item notifications become the message vocabulary with real text deltas;
// the server's approval and question requests go to the phone through the approval broker (§9) and are
// denied after the approval timeout (S8). agentd sends one prompt at a time and queues the rest, as for
// Claude and pi.
//
// Provisional choices for the open owner decisions of §13: the app-server is agentd's own child, not
// the shared daemon (1); "deny" answers decline, so the turn goes on without the command (3). New,
// resumed and forked threads open with approvalPolicy on-request, sandbox workspace-write and the user
// as approvals reviewer whatever config.toml or the parent thread says, and every turn/start repeats
// them (sandboxPolicy is the per-turn form of sandbox, §7.5), so a hosted session never runs a command
// outside the sandbox, nor has one approved by a reviewer agent, without asking the phone.

const (
	approvalPolicy  = "on-request"
	sandboxMode     = "workspace-write"
	approvalsByUser = "user"
)

// turnSandbox is sandboxMode as a turn/start sandboxPolicy (SandboxPolicy, tagged by "type").
var turnSandbox = map[string]any{"type": "workspaceWrite"}

// errWriterConflict is Codex's refusal to open a thread another process writes (§6.2).
const errWriterConflict = "already has an active writer"

var errClosing = errors.New("the hosted process is ending")

// notInstalled is a 501: the API knows codex, this machine cannot run it.
type notInstalled string

func (e notInstalled) Error() string        { return string(e) }
func (e notInstalled) Is(target error) bool { return target == provider.ErrNotImplemented }

type startMode int

const (
	startNew startMode = iota
	startResume
	startFork
)

type hosted struct {
	a       *Adapter
	id      string // thread id, set once the thread is open
	cwd     string
	started time.Time
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	rpc     *rpcConn
	exited  chan struct{}
	smu     sync.Mutex
	stderr  bytes.Buffer // guarded by smu
	version string       // from initialize.userAgent

	mu       sync.Mutex
	busy     bool
	closing  bool
	turnID   string
	queue    []string
	asks     map[string]context.CancelFunc // pending server requests, by JSON-RPC id
	items    map[string]itemInfo           // started tool items, by item id
	sawText  bool
	lastText string
	lastErr  string
	in, out  int64
	turnAt   time.Time
	idle     *time.Timer
}

type itemInfo struct {
	name  string
	input map[string]any
}

func (a *Adapter) hostedSession(id string) (*hosted, bool) {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	h, ok := a.hosts[id]
	return h, ok
}

// IsHosted reports whether agentd runs the session.
func (a *Adapter) IsHosted(id string) bool {
	_, ok := a.hostedSession(id)
	return ok
}

func (a *Adapter) hostedIDs() []string {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	out := make([]string, 0, len(a.hosts))
	for id := range a.hosts {
		out = append(out, id)
	}
	return out
}

// installed reports whether the codex executable can be run (hosting needs it; following does not).
func (a *Adapter) installed() error {
	if _, err := exec.LookPath(a.opts.Bin); err != nil {
		return notInstalled(fmt.Sprintf("Codex is not installed here (%q not found): codex sessions can be followed but not started or resumed", a.opts.Bin))
	}
	return nil
}

func (h *hosted) pid() int {
	if h.cmd == nil || h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

// start runs an app-server and opens a thread in it: a new one in cwd, the thread threadID resumed, or
// a fork of it. The thread id is Codex's (a new thread's id comes from thread/start).
func (a *Adapter) start(mode startMode, threadID, cwd, model string) (*hosted, error) {
	if err := a.installed(); err != nil {
		return nil, err
	}
	cmd := exec.Command(a.opts.Bin, "app-server")
	cmd.Dir = cwd
	cmd.Env = provider.ChildEnv(append(slicesClone(a.opts.HostEnv), "CODEX_HOME="+a.opts.Home))
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	h := &hosted{a: a, cwd: cwd, started: time.Now(), cmd: cmd, exited: make(chan struct{}),
		asks: map[string]context.CancelFunc{}, items: map[string]itemInfo{}}
	cmd.Stderr = writerFunc(func(p []byte) (int, error) {
		h.smu.Lock()
		defer h.smu.Unlock()
		if h.stderr.Len() < 4096 {
			h.stderr.Write(p)
		}
		return len(p), nil
	})
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	h.stdin = stdin
	h.rpc = newRPC(stdin)
	h.rpc.onNotify = h.notification
	h.rpc.onRequest = h.serverRequest
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", a.opts.Bin, err)
	}
	a.log().Info("hosted codex app-server started", "pid", cmd.Process.Pid, "cwd", cwd, "experimental", true)
	go h.read(stdout)

	id, err := h.open(mode, threadID, cwd, model)
	if err != nil {
		h.kill()
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
		}
		if strings.Contains(err.Error(), errWriterConflict) {
			return nil, provider.ErrSessionLive
		}
		return nil, fmt.Errorf("codex app-server: %w%s", err, h.stderrTail())
	}
	a.hmu.Lock()
	h.mu.Lock()
	h.id = id
	h.mu.Unlock()
	a.hosts[id] = h
	a.wasHosted[id] = true
	a.hmu.Unlock()
	a.forgetLiveness()
	a.log().Info("hosted codex thread open", "session", id, "pid", cmd.Process.Pid)
	return h, nil
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }

// open does the handshake (§7.2) and opens the thread (§7.3).
func (h *hosted) open(mode startMode, threadID, cwd, model string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), h.a.opts.StartTimeout)
	defer cancel()
	res, err := h.rpc.call(ctx, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "agentd", "title": "agentd", "version": h.a.opts.Version},
		"capabilities": map[string]any{"experimentalApi": true},
	})
	if err != nil {
		return "", err
	}
	var init struct {
		UserAgent string `json:"userAgent"`
	}
	_ = json.Unmarshal(res, &init)
	h.version = versionOf(init.UserAgent)
	if err := h.rpc.notify("initialized", nil); err != nil {
		return "", err
	}
	// The same safety settings for all three: thread/fork takes them as resume does (§7.3), and without
	// them a fork would run with the parent's or config.toml's sandbox (danger-full-access never asks).
	params := map[string]any{"approvalPolicy": approvalPolicy, "approvalsReviewer": approvalsByUser, "sandbox": sandboxMode}
	if cwd != "" {
		params["cwd"] = cwd
	}
	var method string
	switch mode {
	case startNew:
		method = "thread/start"
		params["serviceName"] = "agentd"
	case startResume:
		method = "thread/resume"
		params["threadId"], params["excludeTurns"] = threadID, true
	case startFork:
		method = "thread/fork"
		params["threadId"] = threadID
	}
	if model != "" && mode != startFork {
		params["model"] = model
	}
	res, err = h.rpc.call(ctx, method, params)
	if err != nil {
		return "", err
	}
	var opened struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(res, &opened) != nil || !provider.ValidID(opened.Thread.ID) {
		return "", fmt.Errorf("%s returned no usable thread id", method)
	}
	return opened.Thread.ID, nil
}

// versionOf takes "codex_cli_rs/0.171.0 (Linux …) …" apart: the text after the first '/' up to a space.
func versionOf(ua string) string {
	_, v, ok := strings.Cut(ua, "/")
	if !ok {
		return ""
	}
	v, _, _ = strings.Cut(v, " ")
	return v
}

func (h *hosted) stderrTail() string {
	h.smu.Lock()
	defer h.smu.Unlock()
	if s := strings.TrimSpace(h.stderr.String()); s != "" {
		return ": " + event.Truncate(event.OneLine(s), 300)
	}
	return ""
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (h *hosted) threadID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.id
}

func (h *hosted) publish(msgs ...event.Message) {
	id := h.threadID()
	if len(msgs) > 0 && id != "" && h.a.opts.Sink != nil {
		h.a.opts.Sink.Publish(id, msgs...)
	}
}

func (h *hosted) status(state string) event.Status {
	return event.Status{State: state, SessionID: h.threadID(), Provider: Name}
}

func (h *hosted) prompt(text string) error {
	h.mu.Lock()
	select {
	case <-h.exited:
		h.mu.Unlock()
		return errors.New("the hosted session has ended")
	default:
	}
	if h.closing {
		h.mu.Unlock()
		return errClosing
	}
	if h.busy {
		h.queue = append(h.queue, text)
		n := len(h.queue)
		h.mu.Unlock()
		h.publish(event.Notification{Title: "Queued", Message: fmt.Sprintf("Sent when the current turn ends (%d waiting)", n)})
		return nil
	}
	h.busy, h.sawText, h.lastText, h.lastErr, h.turnID = true, false, "", "", ""
	h.in, h.out, h.turnAt = 0, 0, time.Now()
	if h.idle != nil {
		h.idle.Stop()
	}
	id := h.id
	h.mu.Unlock()
	h.publish(event.UserPrompt{Text: text}, h.status(event.StateBusy))
	ctx, cancel := context.WithTimeout(context.Background(), h.a.opts.StartTimeout)
	defer cancel()
	res, err := h.rpc.call(ctx, "turn/start", map[string]any{
		"threadId": id, "input": []any{map[string]any{"type": "text", "text": text}},
		"approvalPolicy": approvalPolicy, "approvalsReviewer": approvalsByUser, "sandboxPolicy": turnSandbox,
	})
	if err != nil {
		h.mu.Lock()
		h.busy = false
		h.mu.Unlock()
		h.publish(event.Error{Message: "Codex refused the prompt: " + err.Error()}, h.status(event.StateIdle))
		return fmt.Errorf("turn/start: %w", err)
	}
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(res, &started) == nil && started.Turn.ID != "" {
		h.mu.Lock()
		if h.busy && h.turnID == "" {
			h.turnID = started.Turn.ID
		}
		h.mu.Unlock()
	}
	return nil
}

// interrupt stops the running turn (turn/interrupt needs its id, §7.5) and drops the queue.
func (h *hosted) interrupt() error {
	h.mu.Lock()
	dropped := len(h.queue)
	h.queue = nil
	busy, turn, id := h.busy, h.turnID, h.id
	h.mu.Unlock()
	if dropped > 0 {
		h.publish(event.Notification{Title: "Interrupted", Message: fmt.Sprintf("%d queued message(s) dropped", dropped)})
	}
	if !busy {
		return provider.RequestError("No turn is running")
	}
	if turn == "" {
		return provider.RequestError("The turn has not started yet: try again")
	}
	ctx, cancel := context.WithTimeout(context.Background(), h.a.opts.StartTimeout)
	defer cancel()
	_, err := h.rpc.call(ctx, "turn/interrupt", map[string]any{"threadId": id, "turnId": turn})
	return err
}

func (h *hosted) state() string {
	h.mu.Lock()
	busy, id := h.busy, h.id
	h.mu.Unlock()
	switch {
	case h.a.opts.Broker != nil && h.a.opts.Broker.Pending(id):
		return event.SessionAwaiting
	case busy:
		return event.SessionBusy
	}
	return event.SessionIdle
}

func (h *hosted) close() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	_ = h.stdin.Close()
}

func (h *hosted) kill() {
	if p := h.cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
	}
}

func (h *hosted) read(stdout io.Reader) {
	h.rpc.read(stdout)
	err := h.cmd.Wait()
	h.mu.Lock()
	busy, queued := h.busy, len(h.queue)
	h.busy, h.queue, h.closing = false, nil, true // prompt answers errClosing now: its caller resumes
	for _, c := range h.asks {
		c()
	}
	if h.idle != nil {
		h.idle.Stop()
	}
	id := h.id
	h.mu.Unlock()
	h.a.log().Info("hosted codex app-server exited", "session", id, "err", err)
	if busy {
		h.publish(event.Result{Success: false, Text: "codex exited" + h.stderrTail(), SessionID: id, Provider: Name}, h.status(event.StateIdle))
	}
	if queued > 0 {
		h.publish(event.Notification{Title: "Session ended", Message: fmt.Sprintf("%d queued message(s) were not sent", queued)})
	}
	if id != "" {
		h.a.hmu.Lock()
		if h.a.hosts[id] == h {
			delete(h.a.hosts, id)
		}
		h.a.hmu.Unlock()
		h.a.forgetLiveness()
		h.a.hostedEnded(id)
	}
	close(h.exited)
}

// --- notifications (§7.6) ---

// item is a v2 ThreadItem (camelCase type) with the fields agentd shows.
type item struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Text             string          `json:"text"`
	Command          string          `json:"command"`
	Cwd              string          `json:"cwd"`
	Status           string          `json:"status"`
	AggregatedOutput *string         `json:"aggregatedOutput"`
	ExitCode         *int            `json:"exitCode"`
	Changes          []fileChange    `json:"changes"`
	Server           string          `json:"server"`
	Tool             string          `json:"tool"`
	Arguments        json.RawMessage `json:"arguments"`
	Result           json.RawMessage `json:"result"`
	Error            json.RawMessage `json:"error"`
	Query            string          `json:"query"`
}

type fileChange struct {
	Path string          `json:"path"`
	Kind json.RawMessage `json:"kind"`
	Diff string          `json:"diff"`
}

type notice struct {
	ThreadID string `json:"threadId"`
	Turn     *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"turn"`
	Item  *item  `json:"item"`
	Delta string `json:"delta"`
	Plan  []struct {
		Step   string `json:"step"`
		Status string `json:"status"`
	} `json:"plan"`
	TokenUsage *struct {
		Last *struct {
			Input  int64 `json:"inputTokens"`
			Output int64 `json:"outputTokens"`
		} `json:"last"`
	} `json:"tokenUsage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	WillRetry bool            `json:"willRetry"`
	RequestID json.RawMessage `json:"requestId"`
}

func (h *hosted) notification(method string, params json.RawMessage) {
	var n notice
	if json.Unmarshal(params, &n) != nil {
		return
	}
	if id := h.threadID(); id == "" || n.ThreadID != "" && n.ThreadID != id {
		return // before the thread is open, or another thread (a sub-agent's)
	}
	switch method {
	case "turn/started":
		if n.Turn != nil {
			h.mu.Lock()
			h.turnID = n.Turn.ID
			h.mu.Unlock()
		}
	case "item/started":
		if n.Item != nil {
			h.publish(h.itemStarted(*n.Item)...)
		}
	case "item/agentMessage/delta":
		if n.Delta != "" {
			h.mu.Lock()
			h.lastText += n.Delta
			h.mu.Unlock()
			h.publish(event.TextDelta{Text: n.Delta})
		}
	case "item/completed":
		if n.Item != nil {
			h.publish(h.itemCompleted(*n.Item)...)
		}
	case "turn/plan/updated":
		p := event.TaskProgress{Total: len(n.Plan)}
		for _, s := range n.Plan {
			switch s.Status {
			case "completed":
				p.Completed++
			case "inProgress", "in_progress":
				if p.Current == "" {
					p.Current = s.Step
				}
			}
		}
		h.publish(p)
	case "thread/tokenUsage/updated":
		if n.TokenUsage != nil && n.TokenUsage.Last != nil {
			h.mu.Lock()
			h.in += n.TokenUsage.Last.Input
			h.out += n.TokenUsage.Last.Output
			h.mu.Unlock()
		}
	case "turn/completed":
		if n.Turn != nil {
			msg := ""
			if n.Turn.Error != nil {
				msg = n.Turn.Error.Message
			}
			h.settled(n.Turn.Status, msg)
		}
	case "error":
		if n.Error == nil {
			return
		}
		if n.WillRetry {
			h.publish(event.Notification{Title: "Codex", Message: "Retrying: " + event.Truncate(event.OneLine(n.Error.Message), 200)})
			return
		}
		h.mu.Lock()
		h.lastErr = n.Error.Message
		h.mu.Unlock()
		h.publish(event.Error{Message: n.Error.Message})
	case "serverRequest/resolved":
		// Answered (by agentd), or cleared by the turn's end: an ask still open is over.
		h.mu.Lock()
		cancel := h.asks[string(n.RequestID)]
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

// toolOf names an item the way tool_start and permission_request show it, with its input.
func toolOf(it item) (string, map[string]any, bool) {
	switch it.Type {
	case "commandExecution":
		in := map[string]any{"command": it.Command}
		if it.Cwd != "" {
			in["cwd"] = it.Cwd
		}
		return "shell", in, true
	case "fileChange":
		in := map[string]any{}
		if len(it.Changes) > 0 {
			in["path"] = it.Changes[0].Path
			paths := make([]string, 0, len(it.Changes))
			for _, c := range it.Changes {
				paths = append(paths, c.Path)
			}
			in["paths"] = paths
		}
		return "apply_patch", in, true
	case "mcpToolCall":
		in := map[string]any{}
		_ = json.Unmarshal(it.Arguments, &in)
		return "mcp__" + it.Server + "__" + it.Tool, in, true
	case "dynamicToolCall":
		in := map[string]any{}
		_ = json.Unmarshal(it.Arguments, &in)
		return it.Tool, in, true
	case "webSearch":
		return "web_search", map[string]any{"query": it.Query}, true
	}
	return "", nil, false
}

func (h *hosted) itemStarted(it item) []event.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch it.Type {
	case "agentMessage":
		msgs := []event.Message{h.statusLocked(event.StateTextStart)}
		if h.sawText {
			msgs = append(msgs, event.TextDelta{Text: "\n\n"})
		}
		h.sawText, h.lastText = true, ""
		return msgs
	case "reasoning":
		return []event.Message{h.statusLocked(event.StateThinkStart)}
	}
	name, in, ok := toolOf(it)
	if !ok {
		return nil
	}
	h.sawText = false
	h.items[it.ID] = itemInfo{name: name, input: in}
	return []event.Message{event.ToolStart{Name: name, ToolID: it.ID}}
}

func (h *hosted) itemCompleted(it item) []event.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch it.Type {
	case "agentMessage":
		if it.Text != "" {
			h.lastText = it.Text
		}
		return []event.Message{h.statusLocked(event.StateTextEnd)}
	case "reasoning":
		return []event.Message{h.statusLocked(event.StateThinkEnd)}
	}
	name, in, ok := toolOf(it)
	if !ok {
		return nil
	}
	if started, ok := h.items[it.ID]; ok && len(in) == 0 {
		in = started.input
	}
	delete(h.items, it.ID)
	return []event.Message{event.ToolEnd{Name: name, ToolID: it.ID, Summary: event.Summarize(name, in),
		Detail: event.ToolDetail{Input: in, Output: event.Truncate(itemOutput(it), maxOutput)}}}
}

// itemOutput is what a finished tool item shows: command output, the diffs, the MCP result or error.
func itemOutput(it item) string {
	switch it.Type {
	case "commandExecution":
		out := ""
		if it.AggregatedOutput != nil {
			out = *it.AggregatedOutput
		}
		if it.Status == "declined" {
			return strings.TrimSpace(out + "\n(declined)")
		}
		if it.ExitCode != nil && *it.ExitCode != 0 {
			out = strings.TrimRight(out, "\n") + fmt.Sprintf("\n(exit code %d)", *it.ExitCode)
		}
		return out
	case "fileChange":
		diffs := make([]string, 0, len(it.Changes))
		for _, c := range it.Changes {
			diffs = append(diffs, c.Diff)
		}
		out := strings.Join(diffs, "\n")
		if it.Status == "declined" {
			out = strings.TrimSpace(out + "\n(declined)")
		}
		return out
	case "mcpToolCall", "dynamicToolCall":
		if len(it.Error) > 0 && string(it.Error) != "null" {
			return errorText(it.Error)
		}
		if len(it.Result) > 0 {
			return string(it.Result)
		}
	}
	return ""
}

func (h *hosted) statusLocked(state string) event.Status {
	return event.Status{State: state, SessionID: h.id, Provider: Name}
}

// settled ends the turn on turn/completed (status completed | interrupted | failed) and sends the next
// queued prompt.
func (h *hosted) settled(status, errMsg string) {
	h.mu.Lock()
	if !h.busy {
		h.mu.Unlock()
		return
	}
	h.busy, h.turnID = false, ""
	res := event.Result{Success: status == "completed" && h.lastErr == "", Text: h.lastText, SessionID: h.id, Provider: Name,
		DurationMs: event.Ptr(time.Since(h.turnAt).Milliseconds()), InputTokens: event.Ptr(h.in), OutputTokens: event.Ptr(h.out)}
	var publishErr string
	switch {
	case status == "interrupted":
		res.Text = "Interrupted by user"
	case status == "failed" || errMsg != "":
		res.Success = false
		if errMsg != "" && errMsg != h.lastErr {
			publishErr = errMsg
		}
		res.Text = firstNonEmpty(errMsg, h.lastErr, "The turn failed")
	case h.lastErr != "":
		res.Text = h.lastErr
	}
	for _, c := range h.asks { // the turn is over: so are its requests
		c()
	}
	var next string
	if len(h.queue) > 0 && !h.closing {
		next, h.queue = h.queue[0], h.queue[1:]
	}
	h.mu.Unlock()
	if publishErr != "" {
		h.publish(event.Error{Message: publishErr})
	}
	h.publish(res, h.status(event.StateIdle))
	if next != "" {
		go func() { _ = h.prompt(next) }() // not on the reader goroutine: turn/start waits for its answer
		return
	}
	h.armIdle()
}

func (h *hosted) armIdle() {
	d := h.a.opts.IdleTimeout
	if d <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idle != nil {
		h.idle.Stop()
	}
	h.idle = time.AfterFunc(d, func() {
		h.mu.Lock()
		idle := !h.busy && len(h.queue) == 0 && len(h.asks) == 0 && !h.closing
		if idle {
			h.closing = true
		}
		h.mu.Unlock()
		if !idle {
			return
		}
		h.a.log().Info("hosted codex idle, ending it", "session", h.threadID(), "after", d)
		_ = h.stdin.Close()
		select { // the app-server is expected to end at EOF on stdin [I]; make sure it does
		case <-h.exited:
		case <-time.After(10 * time.Second):
			h.kill()
		}
	})
}

// --- server requests (§9) ---

// Decisions agentd sends for the phone's answers. "deny" is decline (the turn continues without the
// command); cancel would also interrupt the turn (owner decision 3 of §13, provisional).
var decisionFor = map[string]string{approval.Allow: "accept", approval.AllowAlways: "acceptForSession", approval.Deny: "decline"}

type serverParams struct {
	ItemID             string          `json:"itemId"`
	Reason             string          `json:"reason"`
	Command            string          `json:"command"`
	Cwd                string          `json:"cwd"`
	AvailableDecisions []any           `json:"availableDecisions"`
	Permissions        json.RawMessage `json:"permissions"`
	Questions          []struct {
		ID       string `json:"id"`
		Header   string `json:"header"`
		Question string `json:"question"`
		Options  []struct {
			Label       string `json:"label"`
			Description string `json:"description"`
		} `json:"options"`
	} `json:"questions"`
}

// offers reports whether availableDecisions (experimental; absent on older servers) includes key.
func (p serverParams) offers(key string) bool {
	if p.AvailableDecisions == nil {
		return true
	}
	for _, d := range p.AvailableDecisions {
		if s, ok := d.(string); ok && s == key {
			return true
		}
	}
	return false
}

func (h *hosted) serverRequest(id json.RawMessage, method string, raw json.RawMessage) {
	var p serverParams
	_ = json.Unmarshal(raw, &p)
	sid := h.threadID()
	req := approval.Request{SessionID: sid, Provider: Name, ToolUseID: p.ItemID, Description: p.Reason,
		Note: "Codex closed the request before an answer", Timeout: h.a.opts.ApprovalTimeout}
	var answer func(approval.Answer, bool) any // nil result: send nothing
	decide := func(ans approval.Answer, ok bool) any {
		if !ok && ans.Decision != approval.Expired {
			return nil // resolved elsewhere (turn ended, interrupted)
		}
		d := decisionFor[ans.Decision]
		if !ok || d == "" {
			d = "decline" // timed out (S8)
		}
		return map[string]any{"decision": d}
	}
	alwaysOffer := json.RawMessage(`["acceptForSession"]`)
	switch method {
	case "item/commandExecution/requestApproval":
		req.ToolName, req.Input = "shell", map[string]any{"command": p.Command}
		if p.Cwd != "" {
			req.Input["cwd"] = p.Cwd
		}
		if p.offers("acceptForSession") {
			req.Suggestions = alwaysOffer
		}
		answer = decide
	case "item/fileChange/requestApproval":
		req.ToolName, req.Input = "apply_patch", map[string]any{}
		h.mu.Lock()
		if it, ok := h.items[p.ItemID]; ok {
			req.Input = it.input
		}
		h.mu.Unlock()
		req.Suggestions = alwaysOffer
		answer = decide
	case "item/permissions/requestApproval":
		// The granted subset of what was asked, for this turn or the session [D-AS "Permission requests"].
		req.ToolName, req.Input = "permissions", map[string]any{"permissions": json.RawMessage(p.Permissions)}
		req.Suggestions = alwaysOffer
		answer = func(ans approval.Answer, ok bool) any {
			if !ok && ans.Decision != approval.Expired {
				return nil
			}
			none := json.RawMessage(`{}`)
			if strings.HasPrefix(strings.TrimSpace(string(p.Permissions)), "[") {
				none = json.RawMessage(`[]`)
			}
			switch {
			case ok && ans.Decision == approval.Allow:
				return map[string]any{"permissions": json.RawMessage(p.Permissions), "scope": "turn"}
			case ok && ans.Decision == approval.AllowAlways:
				return map[string]any{"permissions": json.RawMessage(p.Permissions), "scope": "session"}
			}
			return map[string]any{"permissions": none, "scope": "turn"}
		}
	case "item/tool/requestUserInput":
		req.Kind, req.ToolName = approval.Question, "request_user_input"
		ids := map[string]string{} // question text -> Codex's question id
		for _, q := range p.Questions {
			eq := event.Question{Question: firstNonEmpty(q.Question, q.Header, q.ID), Header: q.Header}
			for _, o := range q.Options {
				eq.Options = append(eq.Options, event.QuestionOption{Label: o.Label, Description: o.Description})
			}
			ids[eq.Question] = q.ID
			req.Questions = append(req.Questions, eq)
		}
		answer = func(ans approval.Answer, ok bool) any {
			if !ok && ans.Decision != approval.Expired {
				return nil
			}
			out := map[string]any{}
			if ok {
				for text, v := range ans.Answers {
					out[ids[text]] = map[string]any{"answers": []string{v}}
				}
			}
			return map[string]any{"answers": out}
		}
	case "mcpServer/elicitation/request":
		// A form for an MCP server: agentd cannot render its schema, so it declines and says so.
		_ = h.rpc.reply(id, map[string]any{"action": "decline", "content": nil})
		h.publish(event.Notification{Title: "Codex", Message: "An MCP server asked for input; agentd declined it (not supported yet)"})
		return
	default:
		_ = h.rpc.replyError(id, -32601, "agentd does not handle "+method)
		return
	}
	if h.a.opts.Broker == nil || sid == "" {
		_ = h.rpc.reply(id, answer(approval.Answer{Decision: approval.Expired}, false))
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	key := string(id)
	h.mu.Lock()
	h.asks[key] = cancel
	h.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.asks, key)
			h.mu.Unlock()
		}()
		ans, ok := h.a.opts.Broker.Ask(ctx, req)
		if res := answer(ans, ok); res != nil {
			_ = h.rpc.reply(id, res)
		}
	}()
}

// --- adapter side ---

// Prompt starts a hosted Codex thread, sends to a hosted one, or resumes (or forks) an ended one. A
// thread live elsewhere is driven through its TUI's tmux pane when it has one, else 409.
func (a *Adapter) Prompt(ctx context.Context, req provider.PromptRequest) (string, error) {
	if a.opts.Sink == nil {
		if req.SessionID != "" {
			if s, ok, _ := a.Lookup(ctx, req.SessionID); ok && s.Liveness == provider.Terminal {
				return "", provider.ErrSessionLive
			}
		}
		return "", provider.ErrNotImplemented
	}
	if req.SessionID == "" {
		cwd := firstNonEmpty(req.Cwd, a.opts.DefaultCwd)
		if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() || !filepath.IsAbs(cwd) {
			return "", provider.RequestError(fmt.Sprintf("cwd %q is not an absolute directory", cwd))
		}
		h, err := a.start(startNew, "", cwd, req.Model)
		if err != nil {
			return "", err
		}
		return h.threadID(), h.prompt(req.Text)
	}
	if h, ok := a.hostedSession(req.SessionID); ok && !req.Fork {
		if err := h.prompt(req.Text); !errors.Is(err, errClosing) {
			return req.SessionID, err
		}
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
		}
	}
	s, ok, err := a.Lookup(ctx, req.SessionID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", provider.ErrNotFound
	}
	switch {
	case req.Fork:
		h, err := a.start(startFork, s.ID, s.Cwd, req.Model)
		if err != nil {
			return "", err
		}
		return h.threadID(), h.prompt(req.Text)
	case s.Liveness == provider.Terminal && req.Force:
		return "", provider.ErrSessionLive // S8: never a second process on a live thread
	case s.Liveness == provider.Terminal:
		return s.ID, a.typeInto(s, req)
	}
	if err := provider.Hostable(s, req.Force); err != nil {
		return "", err
	}
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if h, ok := a.hostedSession(s.ID); ok {
		err := h.prompt(req.Text)
		if !errors.Is(err, errClosing) {
			return s.ID, err
		}
		a.startMu.Unlock()
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
		}
		a.startMu.Lock()
		if h, ok := a.hostedSession(s.ID); ok {
			return s.ID, h.prompt(req.Text)
		}
	}
	if fi, err := os.Stat(s.Cwd); err != nil || !fi.IsDir() {
		return "", provider.RequestError(fmt.Sprintf("The session's directory %q no longer exists", s.Cwd))
	}
	if err := a.installed(); err != nil {
		return "", err
	}
	a.opts.Sink.Touch(ctx, s.ID) // history first, then the app-server's events
	h, err := a.start(startResume, s.ID, s.Cwd, req.Model)
	if err != nil {
		return "", err
	}
	return s.ID, h.prompt(req.Text)
}

// typeInto sends a prompt to a Codex TUI in tmux (§11): only between turns, since an approval dialog
// (which is not in the rollout) can be open only during one, and its keys (y, a, p, d, n) would answer it.
func (a *Adapter) typeInto(s provider.Session, req provider.PromptRequest) error {
	if req.Drive != "" && req.Drive != provider.DriveTmux {
		return provider.ConflictError(fmt.Sprintf("Drive %q is not offered for Codex sessions (tmux only)", req.Drive))
	}
	p, ok := a.pane(s)
	if !ok {
		return a.liveConflict(s.ID)
	}
	if s.Status != event.SessionIdle {
		return provider.ConflictError("Codex is running a turn in its terminal: agentd types into it only between turns, when no approval dialog can be open")
	}
	return a.opts.Tmux.SendTextWait(p, req.Text, a.opts.KeyDelay)
}

// liveConflict explains why a live thread cannot be driven.
func (a *Adapter) liveConflict(id string) error {
	if o := a.liveness()[id]; o.daemon {
		return provider.ConflictError("Session is open on Codex's shared app-server (daemon); agentd does not drive daemon sessions (not decided yet)")
	}
	return provider.ErrSessionLive
}

func (a *Adapter) Interrupt(ctx context.Context, id string) error {
	if h, ok := a.hostedSession(id); ok {
		return h.interrupt()
	}
	s, ok, err := a.Lookup(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return provider.ErrNotFound
	}
	if s.Liveness != provider.Terminal {
		return provider.RequestError("Session is not running")
	}
	if p, ok := a.pane(s); ok {
		return a.opts.Tmux.Interrupt(p) // Esc: interrupt_turn in the default keymap
	}
	if err := a.liveConflict(id); !errors.Is(err, provider.ErrSessionLive) {
		return err
	}
	return provider.ConflictError("Session is running in a terminal and cannot be interrupted from here")
}

func (a *Adapter) Permission(_ context.Context, id, reqID, decision string) error {
	if a.opts.Broker == nil {
		return provider.RequestError("No permission pending")
	}
	return a.opts.Broker.Permission(id, reqID, decision)
}

func (a *Adapter) Question(_ context.Context, id, reqID string, answers map[string]string) error {
	if a.opts.Broker == nil {
		return provider.RequestError("No question pending")
	}
	return a.opts.Broker.Question(id, reqID, answers)
}

// hostedEnded lets the follower catch up silently with what the process wrote.
func (a *Adapter) hostedEnded(id string) {
	a.mu.Lock()
	f := a.followers[id]
	a.mu.Unlock()
	if f != nil {
		f.drain()
		return
	}
	if file, ok := a.find(id); ok {
		a.hmu.Lock()
		a.hostedUntil[id] = file.size
		a.hmu.Unlock()
	}
}

// Close ends every hosted process: stdin closed, SIGTERM after the grace period.
func (a *Adapter) Close(grace time.Duration) {
	a.hmu.Lock()
	hosts := make([]*hosted, 0, len(a.hosts))
	for _, h := range a.hosts {
		hosts = append(hosts, h)
	}
	a.hmu.Unlock()
	for _, h := range hosts {
		h.close()
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for _, h := range hosts {
		select {
		case <-h.exited:
		case <-timer.C:
			for _, x := range hosts {
				x.kill()
			}
			return
		}
	}
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
