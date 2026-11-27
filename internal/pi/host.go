package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/ids"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// A hosted pi session is "pi --mode rpc" (docs/server-protocols.md §7): commands on stdin, events on
// stdout, one JSON object per line. agentd sends one prompt at a time and queues the rest; agent_settled
// ends a turn; abort interrupts. Extension dialogs (select, confirm, input, editor) go to the phone:
// pi has no tool approval of its own, but an extension that asks through ctx.ui reaches the phone this
// way.

type hostedPi struct {
	a       *Adapter
	id      string
	cwd     string
	started time.Time
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex
	exited  chan struct{}
	stderr  bytes.Buffer // guarded by smu
	smu     sync.Mutex

	mu       sync.Mutex
	busy     bool
	closing  bool
	yielded  bool // a terminal resumed the session: this process is ending and no longer its host
	queue    []string
	dialogs  map[string]context.CancelFunc
	toolArgs map[string]map[string]any // tool_execution_end does not repeat the arguments
	seq      int
	sawText  bool
	lastText string
	lastErr  string
	in, out  int64
	cost     float64
	hasCost  bool
	turnAt   time.Time
	idle     *time.Timer

	// gate is closed when the approval extension reports itself loaded (its setStatus on
	// session_start); nil when the adapter loads no extension. No prompt is sent before (S8).
	gate     chan struct{}
	gateOnce sync.Once
}

var errClosing = errors.New("the hosted process is ending")

// extensionStatusKey is the status the approval extension sets on session_start (approval-extension.ts).
const extensionStatusKey = "agentd-approval"

// defaultExtensionWait is how long a new hosted pi has to report its approval extension loaded.
const defaultExtensionWait = 15 * time.Second

func (a *Adapter) log() *slog.Logger {
	if a.opts.Log != nil {
		return a.opts.Log
	}
	return slog.Default()
}

func (a *Adapter) hostedSession(id string) (*hostedPi, bool) {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	h, ok := a.hosts[id]
	return h, ok
}

// IsHosted reports whether agentd runs the session. A session resumed in a terminal is the
// terminal's, even while the hosted process ends.
func (a *Adapter) IsHosted(id string) bool {
	h, ok := a.hostedSession(id)
	return ok && !h.hasYielded()
}

// takenOver reports whether a pi other than the hosted one has the session open (the user resumed it
// in a terminal: "agentd resume", pi --session <id>, seen in the arguments a pty relay started it
// with or, for a pi that keeps its own, in its command line), as Claude's adapter does: the hosted
// process is then asked to end and the terminal's pi is the session's from now on.
func (a *Adapter) takenOver(id string, h *hostedPi) bool {
	if h.hasYielded() {
		return true
	}
	for _, p := range append(a.relayed(), a.running()...) {
		if p.PID == h.cmd.Process.Pid || slices.Contains(p.Args, "--fork") {
			continue
		}
		if s := idFromName(procscan.Flag(p.Args, "--session", "--session-id")); len(s) >= 8 && strings.HasPrefix(id, s) {
			if h.yield() {
				a.log().Info("session resumed in a terminal: ending its hosted process", "session", id, "terminal_pid", p.PID)
			}
			return true
		}
	}
	return false
}

// hostedPIDs lists the processes agentd hosts, which are not terminal sessions.
func (a *Adapter) hostedPIDs() map[int]bool {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	out := make(map[int]bool, len(a.hosts))
	for _, h := range a.hosts {
		out[h.cmd.Process.Pid] = true
	}
	return out
}

// startPi runs pi for a new session (id, cwd), a resumed one (path) or a fork of one (from + new id).
func (a *Adapter) startPi(id, cwd, resumePath, forkPath, model string) (*hostedPi, error) {
	args := []string{"--mode", "rpc"}
	switch {
	case forkPath != "":
		args = append(args, "--fork", forkPath, "--session-id", id)
	case resumePath != "":
		args = append(args, "--session", resumePath)
	default:
		args = append(args, "--session-id", id)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if a.opts.Extension != "" {
		// Without its approval extension a hosted pi would run every tool unasked: do not start it.
		if err := InstallExtension(a.opts.Extension); err != nil {
			return nil, err
		}
		args = append(args, "-e", a.opts.Extension)
	}
	cmd := exec.Command(a.opts.Bin, args...)
	cmd.Dir = cwd
	cmd.Env = provider.ChildEnv(a.opts.HostEnv)
	cmd.WaitDelay = 5 * time.Second // a descendant holding stderr must not keep the host registered
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	h := &hostedPi{a: a, id: id, cwd: cwd, started: time.Now(), cmd: cmd, exited: make(chan struct{}), dialogs: map[string]context.CancelFunc{}, toolArgs: map[string]map[string]any{}}
	if a.opts.Extension != "" {
		h.gate = make(chan struct{})
	}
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
	a.hmu.Lock()
	a.hosts[id] = h
	a.wasHosted[id] = true
	a.hmu.Unlock()
	if err := cmd.Start(); err != nil {
		a.hmu.Lock()
		delete(a.hosts, id)
		a.hmu.Unlock()
		return nil, fmt.Errorf("start %s: %w", a.opts.Bin, err)
	}
	a.log().Info("hosted pi started", "session", id, "pid", cmd.Process.Pid, "cwd", cwd)
	go h.read(stdout)
	if err := h.waitGate(); err != nil {
		// pi may start without an extension it could not load, or a newer pi may not run it: a pi
		// whose gate never reported in would run every tool unasked.
		a.log().Error("hosted pi ended: its approval extension did not load", "session", id, "err", err)
		h.kill()
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
		}
		return nil, err
	}
	return h, nil
}

// waitGate waits until the approval extension has reported itself loaded (immediately when the
// adapter loads none).
func (h *hostedPi) waitGate() error {
	if h.gate == nil {
		return nil
	}
	wait := h.a.opts.ExtensionWait
	if wait <= 0 {
		wait = defaultExtensionWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-h.gate:
		return nil
	case <-h.exited:
		return fmt.Errorf("pi exited before its approval extension loaded%s", h.stderrTail())
	case <-t.C:
		return fmt.Errorf("pi did not report its approval extension (%s) loaded within %s", h.a.opts.Extension, wait)
	}
}

func (h *hostedPi) openGate() {
	if h.gate != nil {
		h.gateOnce.Do(func() { close(h.gate) })
	}
}

// stderrTail is ": <what pi wrote to stderr>", or "" when it wrote nothing.
func (h *hostedPi) stderrTail() string {
	h.smu.Lock()
	defer h.smu.Unlock()
	if s := strings.TrimSpace(h.stderr.String()); s != "" {
		return ": " + event.Truncate(event.OneLine(s), 300)
	}
	return ""
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func (h *hostedPi) publish(msgs ...event.Message) {
	if len(msgs) > 0 && h.a.opts.Sink != nil {
		h.a.opts.Sink.Publish(h.id, msgs...)
	}
}

func (h *hostedPi) status(state string) event.Status {
	return event.Status{State: state, SessionID: h.id, Provider: Name}
}

func (h *hostedPi) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, err = h.stdin.Write(append(b, '\n'))
	return err
}

func (h *hostedPi) prompt(text string) error {
	if err := h.waitGate(); err != nil { // startPi waited already: this only guards a racing caller
		return err
	}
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
	h.busy, h.sawText, h.lastText, h.lastErr = true, false, "", ""
	h.in, h.out, h.cost, h.hasCost, h.turnAt = 0, 0, 0, false, time.Now()
	if h.idle != nil {
		h.idle.Stop()
	}
	h.seq++
	id := fmt.Sprintf("agentd_p%d", h.seq)
	h.mu.Unlock()
	h.publish(event.UserPrompt{Text: text}, h.status(event.StateBusy))
	if err := h.send(map[string]any{"id": id, "type": "prompt", "message": text}); err != nil {
		h.mu.Lock()
		h.busy = false
		h.mu.Unlock()
		h.publish(event.Error{Message: "Could not write to pi: " + err.Error()}, h.status(event.StateIdle))
		return err
	}
	return nil
}

func (h *hostedPi) interrupt() error {
	h.mu.Lock()
	dropped := len(h.queue)
	h.queue = nil
	h.seq++
	id := fmt.Sprintf("agentd_a%d", h.seq)
	h.mu.Unlock()
	if dropped > 0 {
		h.publish(event.Notification{Title: "Interrupted", Message: fmt.Sprintf("%d queued message(s) dropped", dropped)})
	}
	return h.send(map[string]any{"id": id, "type": "abort"})
}

func (h *hostedPi) state() string {
	h.mu.Lock()
	busy := h.busy
	h.mu.Unlock()
	switch {
	case h.a.opts.Broker != nil && h.a.opts.Broker.Pending(h.id):
		return event.SessionAwaiting
	case busy:
		return event.SessionBusy
	}
	return event.SessionIdle
}

// yield hands the session over to a terminal that resumed it: the process ends as close does, once.
func (h *hostedPi) yield() bool {
	h.mu.Lock()
	first := !h.yielded
	h.yielded = true
	h.mu.Unlock()
	if first {
		h.close()
	}
	return first
}

func (h *hostedPi) hasYielded() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.yielded
}

func (h *hostedPi) close() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	h.closeStdin()
}

func (h *hostedPi) closeStdin() {
	h.wmu.Lock()
	_ = h.stdin.Close()
	h.wmu.Unlock()
}

func (h *hostedPi) kill() {
	if p := h.cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
	}
}

func (h *hostedPi) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			h.handle(line)
		}
		if err != nil {
			break
		}
	}
	err := h.cmd.Wait()
	h.mu.Lock()
	busy, queued := h.busy, len(h.queue)
	h.busy, h.queue = false, nil
	for _, c := range h.dialogs {
		c()
	}
	if h.idle != nil {
		h.idle.Stop()
	}
	h.closing = true // prompt answers errClosing now: its caller waits for exited, then resumes
	h.mu.Unlock()
	h.a.log().Info("hosted pi exited", "session", h.id, "err", err)
	if busy {
		text := "pi exited" + h.stderrTail()
		h.publish(event.Result{Success: false, Text: text, SessionID: h.id, Provider: Name}, h.status(event.StateIdle))
	}
	if queued > 0 {
		h.publish(event.Notification{Title: "Session ended", Message: fmt.Sprintf("%d queued message(s) were not sent", queued)})
	}
	// Unregistered and caught up before exited is closed: whoever waits on it then finds the session
	// ended, not this dead host.
	h.a.hmu.Lock()
	if h.a.hosts[h.id] == h {
		delete(h.a.hosts, h.id)
	}
	h.a.hmu.Unlock()
	h.a.hostedEnded(h.id)
	close(h.exited)
}

// rpcLine is the part of an rpc event agentd reads.
type rpcLine struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Command string `json:"command"`
	Success *bool  `json:"success"`
	Error   string `json:"error"`
	Event   *struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	} `json:"assistantMessageEvent"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       map[string]any  `json:"args"`
	Result     json.RawMessage `json:"result"`
	IsError    bool            `json:"isError"`
	Message    json.RawMessage `json:"message"` // turn_end: the assistant message; dialogs: a string
	Aborted    bool            `json:"aborted"`
	// extension_ui_request
	Method    string   `json:"method"`
	Title     string   `json:"title"`
	Options   []string `json:"options"`
	Timeout   int64    `json:"timeout"`
	StatusKey string   `json:"statusKey"`
	// extension_error
	ExtensionPath string `json:"extensionPath"`
	Hook          string `json:"event"`
}

func (h *hostedPi) handle(line []byte) {
	var ev rpcLine
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	switch ev.Type {
	case "message_update":
		if ev.Event != nil {
			h.publish(h.assistantEvent(ev.Event.Type, ev.Event.Delta)...)
		}
	case "tool_execution_start":
		h.mu.Lock()
		h.sawText = false
		h.toolArgs[ev.ToolCallID] = ev.Args
		h.mu.Unlock()
		h.publish(event.ToolStart{Name: ev.ToolName, ToolID: ev.ToolCallID})
	case "tool_execution_end":
		h.mu.Lock()
		if args, ok := h.toolArgs[ev.ToolCallID]; ok && ev.Args == nil {
			ev.Args = args
		}
		delete(h.toolArgs, ev.ToolCallID)
		h.mu.Unlock()
		var res struct {
			Content []block `json:"content"`
		}
		_ = json.Unmarshal(ev.Result, &res)
		var out []string
		for _, b := range res.Content {
			if b.Type == "text" {
				out = append(out, b.Text)
			}
		}
		h.publish(event.ToolEnd{Name: ev.ToolName, ToolID: ev.ToolCallID, Summary: event.Summarize(ev.ToolName, ev.Args),
			Detail: event.ToolDetail{Input: ev.Args, Output: event.Truncate(strings.Join(out, "\n"), maxOutput)}})
	case "turn_end":
		var m message
		if json.Unmarshal(ev.Message, &m) == nil {
			h.mu.Lock()
			if m.Usage != nil {
				h.in += m.Usage.Input + m.Usage.CacheRead + m.Usage.CacheWrite
				h.out += m.Usage.Output
				h.cost += m.Usage.Cost.Total
				h.hasCost = true
			}
			if m.StopReason == "error" && m.ErrorMessage != "" {
				h.lastErr = m.ErrorMessage
			}
			h.mu.Unlock()
		}
	case "agent_settled":
		h.settled(ev.Aborted)
	case "response":
		if ev.Success != nil && !*ev.Success && ev.Command == "prompt" {
			h.publish(event.Error{Message: "pi refused the prompt: " + ev.Error})
			h.settled(false)
		}
	case "extension_ui_request":
		if ev.Method == "setStatus" && ev.StatusKey == extensionStatusKey {
			h.openGate()
			return
		}
		h.dialog(ev)
	case "extension_error":
		h.extensionError(ev)
	}
}

// extensionError ends the hosted pi when the approval extension fails: pi logs the error and goes on
// (extensions.md, "Error Handling"), which for this extension could mean tools that run unasked.
func (h *hostedPi) extensionError(ev rpcLine) {
	ext := h.a.opts.Extension
	if ext == "" || filepath.Clean(ev.ExtensionPath) != filepath.Clean(ext) {
		h.a.log().Warn("pi extension error", "session", h.id, "extension", ev.ExtensionPath, "event", ev.Hook, "err", ev.Error)
		return
	}
	h.a.log().Error("hosted pi ended: its approval extension failed", "session", h.id, "event", ev.Hook, "err", ev.Error)
	h.publish(event.Error{Message: "The approval extension failed (" + event.Truncate(event.OneLine(ev.Error), 200) + "), so agentd ended this pi session"})
	h.kill()
}

func (h *hostedPi) assistantEvent(kind, delta string) []event.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch kind {
	case "thinking_start":
		return []event.Message{h.status(event.StateThinkStart)}
	case "thinking_end":
		return []event.Message{h.status(event.StateThinkEnd)}
	case "text_start":
		msgs := []event.Message{h.status(event.StateTextStart)}
		if h.sawText {
			msgs = append(msgs, event.TextDelta{Text: "\n\n"})
			h.lastText = ""
		}
		h.sawText = true
		return msgs
	case "text_delta":
		if delta == "" {
			return nil
		}
		h.lastText += delta
		return []event.Message{event.TextDelta{Text: delta}}
	case "text_end":
		return []event.Message{h.status(event.StateTextEnd)}
	}
	return nil
}

// settled ends the turn (agent_settled is pi's real idle) and sends the next queued prompt.
func (h *hostedPi) settled(aborted bool) {
	h.mu.Lock()
	if !h.busy {
		h.mu.Unlock()
		return
	}
	h.busy = false
	res := event.Result{Success: !aborted && h.lastErr == "", Text: h.lastText, SessionID: h.id, Provider: Name,
		DurationMs: event.Ptr(time.Since(h.turnAt).Milliseconds()), InputTokens: event.Ptr(h.in), OutputTokens: event.Ptr(h.out)}
	switch {
	case aborted:
		res.Text = "Interrupted by user"
	case h.lastErr != "":
		res.Text = h.lastErr
	}
	if h.hasCost {
		res.CostUsd = event.Ptr(h.cost)
	}
	var next string
	if len(h.queue) > 0 && !h.closing {
		next, h.queue = h.queue[0], h.queue[1:]
	}
	h.mu.Unlock()
	h.publish(res, h.status(event.StateIdle))
	if next != "" {
		_ = h.prompt(next)
		return
	}
	h.armIdle()
}

func (h *hostedPi) armIdle() {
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
		// Decided and marked under one lock: a prompt arriving now gets errClosing and resumes.
		h.mu.Lock()
		idle := !h.busy && len(h.queue) == 0 && len(h.dialogs) == 0 && !h.closing
		if idle {
			h.closing = true
		}
		h.mu.Unlock()
		if idle {
			h.a.log().Info("hosted pi idle, ending it", "session", h.id, "after", d)
			h.closeStdin()
		}
	})
}

// dialog sends an extension dialog to the phone: confirm as a permission, select as a question with
// options, input and editor as a question with a free answer. Other methods need no answer.
func (h *hostedPi) dialog(ev rpcLine) {
	var text string
	_ = json.Unmarshal(ev.Message, &text)
	req := approval.Request{SessionID: h.id, Provider: Name, ToolName: ev.Title, ToolUseID: ev.ID,
		Note: "The dialog closed before an answer", Timeout: h.a.opts.ApprovalTimeout}
	switch ev.Method {
	case "confirm":
		req.Description, req.Input = text, map[string]any{"message": text}
		var input map[string]any
		if key, ok := gatedTools[ev.Title]; ok { // the approval extension: title tool, message command or path
			req.Input = map[string]any{key: text}
		} else if json.Unmarshal([]byte(text), &input) == nil && input != nil {
			// The approval extension on any other tool (MCP, extension tools): the message is its input.
			req.Description, req.Input = "", input
		}
	case "select", "input", "editor":
		q := event.Question{Question: firstNonEmpty(ev.Title, "pi asks")}
		for _, o := range ev.Options {
			q.Options = append(q.Options, event.QuestionOption{Label: o})
		}
		req.Kind, req.Questions = approval.Question, []event.Question{q}
	default:
		return
	}
	if h.a.opts.Broker == nil {
		_ = h.send(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	if ev.Timeout > 0 { // pi resolves the dialog itself when its timeout passes
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(ev.Timeout)*time.Millisecond)
	}
	h.mu.Lock()
	h.dialogs[ev.ID] = cancel
	h.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.dialogs, ev.ID)
			h.mu.Unlock()
		}()
		ans, ok := h.a.opts.Broker.Ask(ctx, req)
		resp := map[string]any{"type": "extension_ui_response", "id": ev.ID}
		switch {
		case !ok && ans.Decision == approval.Expired && ev.Method == "confirm": // the phone did not answer in time (S8)
			resp["confirmed"] = false
		case !ok && ans.Decision == approval.Expired:
			resp["cancelled"] = true
		case !ok:
			return
		case ev.Method == "confirm":
			resp["confirmed"] = ans.Allowed()
		default:
			resp["value"] = ans.Answers[req.Questions[0].Question]
		}
		_ = h.send(resp)
	}()
}

// --- adapter side ---

// Prompt starts a hosted pi session, sends to a hosted one, or resumes (or forks) an ended one. A pi
// running in a terminal is driven through its tmux pane or agentd's pty relay when it has one, else
// 409.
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
		id := ids.UUID()
		h, err := a.startPi(id, cwd, "", "", req.Model)
		if err != nil {
			return "", err
		}
		return id, h.prompt(req.Text)
	}
	if h, ok := a.hostedSession(req.SessionID); ok && !req.Fork && !a.takenOver(req.SessionID, h) {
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
	f, _ := a.find(s.ID)
	switch {
	case req.Fork:
		id := ids.UUID()
		h, err := a.startPi(id, s.Cwd, "", f.path, req.Model)
		if err != nil {
			return "", err
		}
		return id, h.prompt(req.Text)
	case s.Liveness == provider.Terminal && !req.Force:
		if p, ok := a.pane(s); ok && (req.Drive == "" || req.Drive == provider.DriveTmux) {
			return s.ID, a.opts.Tmux.SendText(p, req.Text)
		}
		if r, ok := a.relay(s); ok && (req.Drive == "" || req.Drive == provider.DrivePTY) {
			return s.ID, a.opts.Term.SendText(r, req.Text, 50*time.Millisecond)
		}
		return "", provider.ErrSessionLive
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
		select { // ending (idle timeout, crash): start a new one once it is gone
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
	a.opts.Sink.Touch(ctx, s.ID) // history first, then the process output
	h, err := a.startPi(s.ID, s.Cwd, f.path, "", req.Model)
	if err != nil {
		return "", err
	}
	return s.ID, h.prompt(req.Text)
}

func (a *Adapter) Interrupt(ctx context.Context, id string) error {
	if h, ok := a.hostedSession(id); ok && !a.takenOver(id, h) {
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
		return a.opts.Tmux.Interrupt(p)
	}
	if r, ok := a.relay(s); ok {
		return a.opts.Term.Interrupt(r)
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

func (a *Adapter) hostedIDs() []string {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	out := make([]string, 0, len(a.hosts))
	for id := range a.hosts {
		out = append(out, id)
	}
	return out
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
	// No follower yet: remember where the process's part ends, so terminal turns after it are shown.
	if file, ok := a.find(id); ok {
		a.hmu.Lock()
		a.hostedUntil[id] = file.size
		a.hmu.Unlock()
	}
}

// Close ends every hosted process: stdin closed, SIGTERM after the grace period.
func (a *Adapter) Close(grace time.Duration) {
	a.hmu.Lock()
	hosts := make([]*hostedPi, 0, len(a.hosts))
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
