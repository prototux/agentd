package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

// A hosted session is a long-lived headless Claude Code process that agentd owns
// (docs/server-protocols.md §2):
//
//	claude -p --input-format stream-json --output-format stream-json --include-partial-messages
//	       --verbose --permission-prompt-tool stdio (--session-id <new> | --resume <id> [--fork-session])
//
// Prompts go to its stdin one turn at a time (agentd queues the rest), permission requests and
// questions arrive as can_use_tool control requests and go to the phone through the approval broker,
// and an interrupt is a control request. stdin stays open for the life of the session: closing it ends
// the session and kills its background tasks.

// sessionEnv are variables a claude process sets for its children. agentd started from a Claude Code
// shell would pass them on and make the hosted process look like that session's child.
var sessionEnv = []string{
	"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH", "CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_MESSAGING_SOCKET",
	"CLAUDE_CODE_MESSAGING_TOKEN", "CLAUDE_PID", "CLAUDE_EFFORT", "CLAUDE_CODE_SSE_PORT",
}

// waitDelay bounds how long Wait waits for the stderr pipe once the process exited: a background
// child that inherited it would otherwise keep the session registered as hosted forever.
const waitDelay = 5 * time.Second

// askUserQuestionPrompt (owner decision, 2026-11-25) tells a hosted Claude to use AskUserQuestion
// instead of asking in plain text: without it, a session started from the phone has been observed
// asking the owner questions as plain text, which the app has no tappable UI for. Only Claude gets
// this (the other providers' own UIs already ask through their question mechanism).
const askUserQuestionPrompt = "The user is driving this session from a phone app. When you need them " +
	"to choose between options or to answer a question, call the AskUserQuestion tool instead of " +
	"asking in plain text: the app shows it as a tappable question. Keep using plain text for " +
	"everything else."

// errClosing: the process is ending (idle timeout); the caller resumes the session in a new one.
var errClosing = errors.New("the hosted process is ending")

// startSpec says which session a new process opens.
type startSpec struct {
	id     string // new session id, or the session to resume / fork from
	resume bool
	fork   bool
	cwd    string
	model  string
}

type hosted struct {
	a       *Adapter
	cwd     string
	started time.Time
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	wmu     sync.Mutex // one writer on stdin at a time
	stderr  *tailBuffer

	idReady chan struct{} // closed once id is known (at once, or at system/init for a fork)
	exited  chan struct{}

	mu       sync.Mutex
	id       string
	early    []event.Message // published before the id was known
	busy     bool
	closing  bool
	yielded  bool // a terminal resumed the session: this process is ending and no longer its host
	queue    []string
	ctl      map[string]context.CancelFunc // can_use_tool requests waiting for the phone
	ctlSeq   int
	parser   *Parser
	blocks   map[int]string // content block types of the message being streamed
	sawText  bool           // a text block was streamed since the last tool call (next one gets a separator)
	lastCost *float64       // total_cost_usd of the previous result (cumulative per process)
	idle     *time.Timer
	subTools map[string]string // subagent tool call -> its parent tool call (S11), bounded
}

func (a *Adapter) hostedSession(id string) (*hosted, bool) {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	h, ok := a.hosts[id]
	return h, ok
}

// IsHosted reports whether agentd runs the session (the hook receiver leaves those alone). A session
// resumed in a terminal is the terminal's, even while the hosted process ends.
func (a *Adapter) IsHosted(id string) bool {
	h, ok := a.hostedSession(id)
	return ok && !h.hasYielded()
}

// start launches a process for spec and, unless it forks, registers it under spec.id at once. A fork
// learns its id from system/init, so the caller writes the prompt and then waits for it.
func (a *Adapter) start(spec startSpec) (*hosted, error) {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--include-partial-messages", "--verbose", "--permission-prompt-tool", "stdio",
		"--append-system-prompt", askUserQuestionPrompt}
	switch {
	case spec.fork:
		args = append(args, "--resume", spec.id, "--fork-session")
	case spec.resume:
		args = append(args, "--resume", spec.id)
	default:
		args = append(args, "--session-id", spec.id)
	}
	if spec.model != "" {
		args = append(args, "--model", spec.model)
	}
	cmd := exec.Command(a.opts.Bin, args...)
	cmd.Dir = spec.cwd
	cmd.Env = provider.ChildEnv(a.opts.HostEnv, sessionEnv...)
	// Wait returns this long after the process exits even if a descendant still holds stderr.
	cmd.WaitDelay = waitDelay
	// Own process group: a Ctrl-C meant for agentd's terminal must not hit the sessions.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	h := &hosted{
		a: a, cwd: spec.cwd, started: time.Now(), cmd: cmd, stderr: &tailBuffer{max: 4096}, idReady: make(chan struct{}), exited: make(chan struct{}),
		ctl: map[string]context.CancelFunc{}, blocks: map[int]string{}, parser: NewParser(""),
	}
	h.parser.StreamText = true
	cmd.Stderr = h.stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	h.stdin = stdin
	if !spec.fork {
		h.setID(spec.id)
	}
	if err := cmd.Start(); err != nil {
		if !spec.fork {
			a.unregister(h)
		}
		return nil, fmt.Errorf("start %s: %w", a.opts.Bin, err)
	}
	a.log().Info("hosted claude started", "session", spec.id, "pid", cmd.Process.Pid, "resume", spec.resume, "fork", spec.fork, "cwd", spec.cwd)
	go h.read(stdout)
	return h, nil
}

func (a *Adapter) unregister(h *hosted) {
	a.hmu.Lock()
	defer a.hmu.Unlock()
	if id := h.sessionID(); id != "" && a.hosts[id] == h {
		delete(a.hosts, id)
	}
}

// setID registers the process under its session id and flushes what it published before.
func (h *hosted) setID(id string) {
	h.mu.Lock()
	if h.id != "" {
		h.mu.Unlock()
		return
	}
	h.id = id
	h.parser.SessionID = id
	early := h.early
	h.early = nil
	h.mu.Unlock()
	h.a.hmu.Lock()
	h.a.hosts[id] = h
	h.a.wasHosted[id] = true
	h.a.hmu.Unlock()
	close(h.idReady)
	for i, m := range early {
		if st, ok := m.(event.Status); ok && st.SessionID == "" {
			st.SessionID = id
			early[i] = st
		}
	}
	h.publish(early...)
}

func (h *hosted) sessionID() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.id
}

// waitID waits for a fork's id.
func (h *hosted) waitID(ctx context.Context, timeout time.Duration) (string, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-h.idReady:
		return h.sessionID(), nil
	case <-h.exited:
		return "", fmt.Errorf("claude exited before it reported the session id: %s", h.stderr.String())
	case <-t.C:
		return "", errors.New("claude did not report the session id in time")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (h *hosted) publish(msgs ...event.Message) {
	if len(msgs) == 0 {
		return
	}
	h.mu.Lock()
	id := h.id
	if id == "" {
		h.early = append(h.early, msgs...)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	if h.a.opts.Sink != nil {
		h.a.opts.Sink.Publish(id, msgs...)
	}
}

func (h *hosted) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	h.wmu.Lock()
	defer h.wmu.Unlock()
	_, err = h.stdin.Write(append(b, '\n'))
	return err
}

func userMessage(text string) map[string]any {
	return map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": text}}
}

// prompt starts a turn now, or queues the text behind the running one.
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
	h.beginLocked()
	h.mu.Unlock()
	h.publish(event.UserPrompt{Text: text}, event.Status{State: event.StateBusy, SessionID: h.sessionID(), Provider: Name})
	if err := h.send(userMessage(text)); err != nil {
		h.mu.Lock()
		h.busy = false
		h.parser.closeTurn()
		h.mu.Unlock()
		h.publish(event.Error{Message: "Could not write to Claude Code: " + err.Error()},
			event.Status{State: event.StateIdle, SessionID: h.sessionID(), Provider: Name})
		return err
	}
	return nil
}

func (h *hosted) beginLocked() {
	h.busy = true
	h.sawText = false
	h.parser.beginTurn()
	if h.idle != nil {
		h.idle.Stop()
	}
}

// interrupt stops the running turn and drops the queued prompts: "stop" means stop.
func (h *hosted) interrupt() error {
	h.mu.Lock()
	dropped := len(h.queue)
	h.queue = nil
	h.ctlSeq++
	reqID := fmt.Sprintf("agentd_int_%d", h.ctlSeq)
	cancels := make([]context.CancelFunc, 0, len(h.ctl))
	for _, c := range h.ctl {
		cancels = append(cancels, c)
	}
	h.mu.Unlock()
	for _, c := range cancels {
		c() // the interrupt ends the tool call those requests were about
	}
	if dropped > 0 {
		h.publish(event.Notification{Title: "Interrupted", Message: fmt.Sprintf("%d queued message(s) dropped", dropped)})
	}
	return h.send(map[string]any{"type": "control_request", "request_id": reqID, "request": map[string]string{"subtype": "interrupt"}})
}

func (h *hosted) status() string {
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

func (h *hosted) pid() int {
	if h.cmd.Process == nil {
		return 0
	}
	return h.cmd.Process.Pid
}

// yield hands the session over to a terminal that resumed it: the process ends as close does, once.
// It reports whether this call did it.
func (h *hosted) yield() bool {
	h.mu.Lock()
	first := !h.yielded
	h.yielded = true
	h.mu.Unlock()
	if first {
		h.close()
	}
	return first
}

func (h *hosted) hasYielded() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.yielded
}

// close ends the session by closing stdin (Claude Code exits on its own).
func (h *hosted) close() {
	h.mu.Lock()
	h.closing = true
	h.mu.Unlock()
	h.closeStdin()
}

func (h *hosted) closeStdin() {
	h.wmu.Lock()
	_ = h.stdin.Close()
	h.wmu.Unlock()
}

// kill ends the process group (shutdown, after close had its chance).
func (h *hosted) kill() {
	if p := h.cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
	}
}

// read handles stdout until the process exits, then cleans up.
func (h *hosted) read(stdout io.Reader) {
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
	h.exit(err)
}

func (h *hosted) exit(err error) {
	h.mu.Lock()
	busy, queued := h.busy, len(h.queue)
	h.busy, h.queue = false, nil
	cancels := make([]context.CancelFunc, 0, len(h.ctl))
	for _, c := range h.ctl {
		cancels = append(cancels, c)
	}
	if h.idle != nil {
		h.idle.Stop()
	}
	closing := h.closing
	h.closing = true // prompt answers errClosing now: its caller waits for exited, then resumes
	h.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	id := h.sessionID()
	h.a.log().Info("hosted claude exited", "session", id, "err", err, "requested", closing)
	if busy {
		text := "Claude Code exited"
		if s := strings.TrimSpace(h.stderr.String()); s != "" {
			text += ": " + event.Truncate(event.OneLine(s), 300)
		}
		h.publish(event.Result{Success: false, Text: text, SessionID: id, Provider: Name},
			event.Status{State: event.StateIdle, SessionID: id, Provider: Name})
	}
	if queued > 0 {
		h.publish(event.Notification{Title: "Session ended", Message: fmt.Sprintf("%d queued message(s) were not sent", queued)})
	}
	// Unregistered and caught up before exited is closed: whoever waits on it then finds the session
	// ended, not this dead host.
	h.a.unregister(h)
	if id != "" {
		h.a.hostedEnded(id)
	}
	close(h.exited)
}

// streamLine is the part of a stdout event agentd reads.
type streamLine struct {
	Type            string          `json:"type"`
	Subtype         string          `json:"subtype"`
	SessionID       string          `json:"session_id"`
	ParentToolUseID *string         `json:"parent_tool_use_id"`
	Event           json.RawMessage `json:"event"`
	RequestID       string          `json:"request_id"`
	Request         json.RawMessage `json:"request"`
	// result
	IsError        bool     `json:"is_error"`
	Result         string   `json:"result"`
	NumTurns       int      `json:"num_turns"`
	DurationMs     int64    `json:"duration_ms"`
	TotalCost      *float64 `json:"total_cost_usd"`
	Usage          *usage   `json:"usage"`
	TerminalReason string   `json:"terminal_reason"`
	Errors         []string `json:"errors"`
	Origin         *origin  `json:"origin"`
}

type streamEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock struct {
		Type string `json:"type"`
	} `json:"content_block"`
	Delta struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"delta"`
}

func (h *hosted) handle(line []byte) {
	var ev streamLine
	if json.Unmarshal(line, &ev) != nil {
		return
	}
	// Subagent output carries its parent tool call: the main conversation shows it as that tool.
	sub := ev.ParentToolUseID != nil && *ev.ParentToolUseID != ""
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" && ev.SessionID != "" {
			h.setID(ev.SessionID)
		}
	case "stream_event":
		if !sub {
			h.publish(h.streamEvent(ev.Event)...)
		}
	case "assistant":
		if !sub {
			h.mu.Lock()
			msgs := h.parser.Feed(line)
			h.mu.Unlock()
			h.publish(msgs...)
		} else {
			h.subagentTools(line, *ev.ParentToolUseID)
		}
	case "user":
		if !sub {
			h.publish(h.user(line)...)
		}
	case "result":
		h.result(ev)
	case "control_request":
		h.controlRequest(ev)
	case "control_cancel_request":
		h.mu.Lock()
		cancel := h.ctl[ev.RequestID]
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
}

func (h *hosted) streamEvent(raw json.RawMessage) []event.Message {
	var se streamEvent
	if json.Unmarshal(raw, &se) != nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	id := h.id
	status := func(s string) event.Message { return event.Status{State: s, SessionID: id, Provider: Name} }
	switch se.Type {
	case "message_start":
		clear(h.blocks)
	case "content_block_start":
		h.blocks[se.Index] = se.ContentBlock.Type
		switch se.ContentBlock.Type {
		case "thinking", "redacted_thinking":
			return []event.Message{status(event.StateThinkStart)}
		case "text":
			return []event.Message{status(event.StateTextStart)}
		case "tool_use":
			h.sawText = false
		}
	case "content_block_delta":
		if se.Delta.Type != "text_delta" || se.Delta.Text == "" {
			return nil
		}
		text := se.Delta.Text
		if h.blocks[se.Index] == "text" {
			if h.sawText {
				text = "\n\n" + text
			}
			h.blocks[se.Index] = "text-open" // the separator goes before the block's first delta only
			h.sawText = true
		}
		return []event.Message{event.TextDelta{Text: text}}
	case "content_block_stop":
		switch h.blocks[se.Index] {
		case "thinking", "redacted_thinking":
			return []event.Message{status(event.StateThinkEnd)}
		case "text", "text-open":
			return []event.Message{status(event.StateTextEnd)}
		}
	}
	return nil
}

// user handles tool results and the text Claude Code adds on the user's behalf (Stop-hook feedback).
func (h *hosted) user(line []byte) []event.Message {
	var r record
	if json.Unmarshal(line, &r) != nil || r.Message == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := r.Message.text(); ok {
		if strings.HasPrefix(s, "Stop hook feedback:") {
			return []event.Message{event.Notification{Title: "Stop hook", Message: event.Truncate(strings.TrimSpace(strings.TrimPrefix(s, "Stop hook feedback:")), maxNotification)}}
		}
		return nil
	}
	var msgs []event.Message
	for _, b := range r.Message.blocks() {
		if b.Type == "tool_result" {
			msgs = append(msgs, h.parser.toolResult(&r, b)...)
		}
	}
	return msgs
}

func (h *hosted) result(ev streamLine) {
	h.mu.Lock()
	var cost *float64
	if ev.TotalCost != nil {
		c := *ev.TotalCost
		if h.lastCost != nil && c >= *h.lastCost {
			c -= *h.lastCost
		}
		cost, h.lastCost = &c, ev.TotalCost
	}
	// --resume can report a stale background task around the first prompt (seen right after it was
	// written): not the end of a turn.
	if ev.NumTurns == 0 && ev.Origin != nil && ev.Origin.Kind == "task-notification" {
		h.mu.Unlock()
		return
	}
	id := h.id
	res := event.Result{Success: !ev.IsError, Text: ev.Result, SessionID: id, Provider: Name, CostUsd: cost,
		Turns: event.Ptr(ev.NumTurns), DurationMs: event.Ptr(ev.DurationMs)}
	if ev.Usage != nil {
		res.InputTokens = event.Ptr(ev.Usage.InputTokens + ev.Usage.CacheCreationInputTokens + ev.Usage.CacheReadInputTokens)
		res.OutputTokens = event.Ptr(ev.Usage.OutputTokens)
	}
	if ev.IsError {
		switch {
		case strings.HasPrefix(ev.TerminalReason, "aborted"):
			res.Text = "Interrupted by user"
		case res.Text == "" && len(ev.Errors) > 0:
			res.Text = strings.Join(ev.Errors, "; ")
		case res.Text == "":
			res.Text = cmpOr(ev.Subtype, "error")
		}
	}
	h.busy = false
	h.parser.closeTurn()
	var next string
	if len(h.queue) > 0 && !h.closing {
		next, h.queue = h.queue[0], h.queue[1:]
	}
	h.mu.Unlock()
	h.publish(res, event.Status{State: event.StateIdle, SessionID: id, Provider: Name})
	if next != "" {
		_ = h.prompt(next)
		return
	}
	h.armIdle()
}

// armIdle ends the process after the idle timeout (hosted processes hold a few hundred MB each).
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
		// Decided and marked under one lock: a prompt arriving now gets errClosing and resumes the
		// session, instead of starting a turn whose stdin is about to close.
		h.mu.Lock()
		idle := !h.busy && len(h.queue) == 0 && len(h.ctl) == 0 && !h.closing
		if idle {
			h.closing = true
		}
		h.mu.Unlock()
		if idle {
			h.a.log().Info("hosted claude idle, ending it", "session", h.sessionID(), "after", d)
			h.closeStdin()
		}
	})
}

type canUseTool struct {
	Subtype     string          `json:"subtype"`
	AgentID     string          `json:"agent_id"` // when Claude Code sends it (newer versions)
	ToolName    string          `json:"tool_name"`
	Input       map[string]any  `json:"input"`
	ToolUseID   string          `json:"tool_use_id"`
	Description string          `json:"description"`
	Suggestions json.RawMessage `json:"permission_suggestions"`
}

func (h *hosted) controlRequest(ev streamLine) {
	var req canUseTool
	_ = json.Unmarshal(ev.Request, &req)
	if req.Subtype != "can_use_tool" {
		// Nothing else is expected without hooks or MCP servers of agentd's own; answer so Claude does
		// not wait.
		_ = h.send(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": ev.RequestID, "error": "agentd does not handle " + req.Subtype}})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.mu.Lock()
	h.ctl[ev.RequestID] = cancel
	h.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			h.mu.Lock()
			delete(h.ctl, ev.RequestID)
			h.mu.Unlock()
		}()
		h.permission(ctx, ev.RequestID, req)
	}()
}

// permission asks the phone and answers Claude. A hook (the global PermissionRequest hook) may decide
// first; Claude then cancels this request and ignores a late answer.
func (h *hosted) permission(ctx context.Context, reqID string, req canUseTool) {
	if h.a.opts.Broker == nil {
		_ = h.answer(reqID, map[string]any{"behavior": "deny", "message": "agentd cannot ask for approval"})
		return
	}
	select {
	case <-h.idReady:
	case <-ctx.Done():
		return
	}
	ar := approval.Request{
		SessionID: h.sessionID(), Provider: Name, ToolName: req.ToolName, ToolUseID: req.ToolUseID,
		Input: req.Input, Description: req.Description, Suggestions: req.Suggestions,
		Note: "Answered elsewhere (a hook, or the turn ended)", Timeout: h.a.opts.ApprovalTimeout,
	}
	ar.AgentID, ar.AgentLabel = h.requestAgent(req)
	if req.ToolName == "AskUserQuestion" {
		ar.Kind, ar.Questions = approval.Question, approval.Questions(req.Input)
	}
	ans, ok := h.a.opts.Broker.Ask(ctx, ar)
	switch {
	case !ok && ans.Decision == approval.Expired: // the phone did not answer in time: deny (S8)
		_ = h.answer(reqID, map[string]any{"behavior": "deny", "message": approval.TimeoutMessage(ar.Timeout)})
	case ok:
		_ = h.answer(reqID, PermissionResponse(ar, ans))
	}
}

// maxSubTools bounds the subagent tool calls a hosted process remembers.
const maxSubTools = 4096

// subagentTools remembers which parent tool call (the Agent tool's) each subagent tool call belongs
// to: a can_use_tool request names only the tool call it asks for.
func (h *hosted) subagentTools(line []byte, parent string) {
	var r struct {
		Message *message `json:"message"`
	}
	if json.Unmarshal(line, &r) != nil || r.Message == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range r.Message.blocks() {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		if h.subTools == nil || len(h.subTools) >= maxSubTools {
			h.subTools = map[string]string{}
		}
		h.subTools[b.ID] = parent
	}
}

// requestAgent names the subagent a permission request comes from: Claude Code's agent_id when it
// sends one, else the agent whose meta file names the parent tool call of the requested one.
func (h *hosted) requestAgent(req canUseTool) (id, label string) {
	sid := h.sessionID()
	if req.AgentID != "" {
		return req.AgentID, h.a.AgentLabel(sid, req.AgentID)
	}
	h.mu.Lock()
	parent := h.subTools[req.ToolUseID]
	h.mu.Unlock()
	if parent == "" {
		return "", ""
	}
	if id, label = h.a.agentForToolUse(sid, parent); id != "" {
		return id, label
	}
	return "", "subagent" // a subagent's, before its meta file appeared
}

// PermissionResponse is the can_use_tool answer for a phone decision.
func PermissionResponse(req approval.Request, ans approval.Answer) map[string]any {
	input := req.Input
	if input == nil {
		input = map[string]any{}
	}
	switch {
	case req.Kind == approval.Question:
		return map[string]any{"behavior": "allow", "updatedInput": approval.WithAnswers(input, ans.Answers)}
	case !ans.Allowed():
		return map[string]any{"behavior": "deny", "message": "Denied from the phone"}
	}
	out := map[string]any{"behavior": "allow", "updatedInput": input}
	if ans.Decision == approval.AllowAlways && len(req.Suggestions) > 0 {
		out["updatedPermissions"] = req.Suggestions
	}
	return out
}

func (h *hosted) answer(reqID string, response map[string]any) error {
	return h.send(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": reqID, "response": response}})
}

// tailBuffer keeps the last bytes written (a process's stderr, for error messages).
type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

func cmpOr(s ...string) string { return firstNonEmpty(s...) }
