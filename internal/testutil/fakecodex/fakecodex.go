// Package fakecodex is a scripted stand-in for "codex app-server" (stdio JSON-RPC), for tests: no model
// runs and no Codex is needed. It follows the protocol as docs/protocols/codex.md describes it (§7, §9;
// written from the docs and source, not from a captured session). A test binary becomes the fake when
// TestMain calls Main with AGENTD_FAKE=codex.
//
// Like Codex it writes a rollout under $CODEX_HOME/sessions/YYYY/MM/DD/ and holds an exclusive flock on
// $CODEX_HOME/thread-writer-locks/<threadId>.lock while it has the thread open; a thread whose lock is
// held elsewhere fails with "thread <id> already has an active writer". AGENTD_FAKE_CODEX_HISTORY picks
// the rollout's history mode (paginated by default, or legacy). Prompts pick the script:
//
//	contains "args"     "args: <argv> policy=<approvalPolicy> sandbox=<sandbox> reviewer=<approvalsReviewer>
//	                    turnSandbox=<sandboxPolicy.type of the last turn/start>" (a fork opened without a
//	                    sandbox reports "inherited": Codex keeps the parent's or config.toml's)
//	contains "run"      a command approval request, then "decision: <decision>"
//	contains "edit"     a file change approval request, then "decision: <decision>"
//	contains "ask"      a requestUserInput question, then "answer: <answer>"
//	contains "plan"     a plan update, then "planned"
//	contains "sleep"    a command that runs until turn/interrupt
//	contains "fail"     an error and a failed turn
//	contains "oddreq"   a server request agentd does not know, then "refused: <error message>"
//	otherwise           "echo: <prompt>"
package fakecodex

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/prototux/agentd/internal/ids"
)

type msg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type fake struct {
	home      string
	paginated bool

	wmu sync.Mutex
	out *json.Encoder

	mu        sync.Mutex
	inited    bool
	threadID  string
	cwd       string
	policy    string
	sandbox   string
	reviewer  string
	turnBox   string // sandboxPolicy.type of the last turn/start that sent one
	rollout   *os.File
	lock      *os.File
	nextReq   int
	replies   map[string]chan msg
	interrupt chan struct{}
	turnN     int
	busy      bool
}

// Main runs the fake and exits.
func Main() {
	if len(os.Args) < 2 || os.Args[1] != "app-server" {
		fmt.Fprintln(os.Stderr, "fakecodex: only 'app-server' is implemented")
		os.Exit(2)
	}
	f := &fake{home: os.Getenv("CODEX_HOME"), paginated: os.Getenv("AGENTD_FAKE_CODEX_HISTORY") != "legacy",
		out: json.NewEncoder(os.Stdout), replies: map[string]chan msg{}}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var m msg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			f.request(m)
		case m.Method != "": // notifications: initialized
		case len(m.ID) > 0: // a reply to one of our requests
			f.mu.Lock()
			ch := f.replies[string(m.ID)]
			delete(f.replies, string(m.ID))
			f.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}
	os.Exit(0) // EOF: the kernel drops the writer lock; the lock file stays behind, as with Codex
}

func (f *fake) send(v any) {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	_ = f.out.Encode(v)
}

func (f *fake) respond(id json.RawMessage, result any) {
	f.send(map[string]any{"id": id, "result": result})
}

func (f *fake) fail(id json.RawMessage, code int, text string) {
	f.send(map[string]any{"id": id, "error": map[string]any{"code": code, "message": text}})
}

func (f *fake) notify(method string, params map[string]any) {
	f.mu.Lock()
	params["threadId"] = f.threadID
	f.mu.Unlock()
	f.send(map[string]any{"method": method, "params": params})
}

// ask sends a server request and waits for agentd's reply.
func (f *fake) ask(method string, params map[string]any) msg {
	f.mu.Lock()
	f.nextReq++
	id := fmt.Sprint(f.nextReq)
	ch := make(chan msg, 1)
	f.replies[id] = ch
	params["threadId"] = f.threadID
	f.mu.Unlock()
	f.send(map[string]any{"id": f.nextReq, "method": method, "params": params})
	r := <-ch
	f.notify("serverRequest/resolved", map[string]any{"requestId": json.RawMessage(id)})
	return r
}

func (f *fake) request(m msg) {
	var p map[string]any
	_ = json.Unmarshal(m.Params, &p)
	str := func(k string) string { s, _ := p[k].(string); return s }
	if m.Method != "initialize" && !f.inited {
		f.fail(m.ID, -32600, "Not initialized")
		return
	}
	switch m.Method {
	case "initialize":
		f.inited = true
		f.respond(m.ID, map[string]any{"userAgent": "codex_cli_rs/0.171.0 (Linux; fake) agentd-test", "codexHome": f.home,
			"platformFamily": "unix", "platformOs": "linux"})
	case "thread/start":
		id := ids.UUID()
		if err := f.open(id, str("cwd"), nil); err != nil {
			f.fail(m.ID, -32600, err.Error())
			return
		}
		f.policy, f.sandbox, f.reviewer = str("approvalPolicy"), str("sandbox"), str("approvalsReviewer")
		f.respond(m.ID, f.thread())
		f.notify("thread/started", f.thread())
	case "thread/resume":
		id := str("threadId")
		path := f.find(id)
		if path == "" {
			f.fail(m.ID, -32600, "no rollout found for thread id "+id)
			return
		}
		if err := f.lockThread(id); err != nil {
			f.fail(m.ID, -32600, err.Error())
			return
		}
		f.rollout, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		f.threadID, f.cwd = id, str("cwd")
		f.policy, f.sandbox, f.reviewer = str("approvalPolicy"), str("sandbox"), str("approvalsReviewer")
		f.respond(m.ID, f.thread())
	case "thread/fork":
		path := f.find(str("threadId"))
		if path == "" {
			f.fail(m.ID, -32600, "no rollout found for thread id "+str("threadId"))
			return
		}
		history, _ := os.ReadFile(path)
		var lines []string
		for _, l := range strings.Split(strings.TrimSpace(string(history)), "\n") {
			if !strings.Contains(l, `"type":"session_meta"`) {
				lines = append(lines, l)
			}
		}
		cwd, _ := os.Getwd()
		if err := f.open(ids.UUID(), cmp.Or(str("cwd"), cwd), lines); err != nil {
			f.fail(m.ID, -32600, err.Error())
			return
		}
		// ThreadForkParams takes the same overrides as resume (§7.3); what is not sent is inherited.
		f.policy, f.sandbox, f.reviewer = cmp.Or(str("approvalPolicy"), "inherited"), cmp.Or(str("sandbox"), "inherited"),
			cmp.Or(str("approvalsReviewer"), "inherited")
		f.respond(m.ID, f.thread())
		f.notify("thread/started", f.thread())
	case "turn/start":
		f.mu.Lock()
		if f.busy {
			f.mu.Unlock()
			f.fail(m.ID, -32600, "a turn is already running")
			return
		}
		f.turnN++
		turn := fmt.Sprintf("turn_%d", f.turnN)
		f.busy, f.interrupt = true, make(chan struct{})
		if v := str("approvalPolicy"); v != "" {
			f.policy = v
		}
		if v := str("approvalsReviewer"); v != "" {
			f.reviewer = v
		}
		if sp, ok := p["sandboxPolicy"].(map[string]any); ok {
			f.turnBox, _ = sp["type"].(string)
		}
		f.mu.Unlock()
		var text string
		if in, ok := p["input"].([]any); ok && len(in) > 0 {
			if part, ok := in[0].(map[string]any); ok {
				text, _ = part["text"].(string)
			}
		}
		f.respond(m.ID, map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress", "items": []any{}}})
		go f.turn(turn, text)
	case "turn/interrupt":
		f.mu.Lock()
		if f.busy && str("turnId") == fmt.Sprintf("turn_%d", f.turnN) {
			close(f.interrupt)
			f.busy = false
		}
		f.mu.Unlock()
		f.respond(m.ID, map[string]any{})
	default:
		f.fail(m.ID, -32601, "method not found: "+m.Method)
	}
}

func (f *fake) thread() map[string]any {
	return map[string]any{"thread": map[string]any{"id": f.threadID, "sessionId": f.threadID, "cwd": f.cwd, "preview": "",
		"status": map[string]any{"type": "idle"}, "turns": []any{}}}
}

func (f *fake) lockThread(id string) error {
	dir := filepath.Join(f.home, "thread-writer-locks")
	_ = os.MkdirAll(dir, 0o755)
	lf, err := os.OpenFile(filepath.Join(dir, id+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	if syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		lf.Close()
		return fmt.Errorf("thread %s already has an active writer", id)
	}
	f.lock = lf
	return nil
}

// open creates a thread's rollout (session_meta first, then the forked history, if any).
func (f *fake) open(id, cwd string, history []string) error {
	if err := f.lockThread(id); err != nil {
		return err
	}
	now := time.Now().UTC()
	dir := filepath.Join(f.home, "sessions", now.Format("2006"), now.Format("01"), now.Format("02"))
	_ = os.MkdirAll(dir, 0o755)
	rf, err := os.Create(filepath.Join(dir, "rollout-"+now.Format("2006-01-02T15-04-05")+"-"+id+".jsonl"))
	if err != nil {
		return err
	}
	f.rollout, f.threadID, f.cwd = rf, id, cwd
	mode := "legacy"
	if f.paginated {
		mode = "paginated"
	}
	f.record("session_meta", map[string]any{"id": id, "session_id": id, "timestamp": now.Format(time.RFC3339Nano), "cwd": cwd,
		"originator": "codex_cli_rs", "cli_version": "0.171.0", "source": "vscode", "model_provider": "openai", "history_mode": mode})
	for _, l := range history {
		_, _ = rf.WriteString(l + "\n")
	}
	f.record("turn_context", map[string]any{"cwd": cwd, "model": "gpt-fake", "approval_policy": "on-request"})
	return nil
}

// find locates a thread's rollout by id, as Codex does.
func (f *fake) find(id string) string {
	m, _ := filepath.Glob(filepath.Join(f.home, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl"))
	if len(m) == 0 {
		return ""
	}
	return m[0]
}

func (f *fake) record(kind string, payload map[string]any) {
	if f.rollout == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "type": kind, "payload": payload})
	_, _ = f.rollout.Write(append(b, '\n'))
}

func (f *fake) event(payload map[string]any) { f.record("event_msg", payload) }

func (f *fake) userRecord(text string) {
	if f.paginated {
		f.event(map[string]any{"type": "item_completed", "item": map[string]any{"type": "UserMessage", "id": ids.Hex(4),
			"content": []any{map[string]any{"type": "text", "text": text}}}})
		return
	}
	f.event(map[string]any{"type": "user_message", "message": text})
}

func (f *fake) agentRecord(text string) {
	if f.paginated {
		f.event(map[string]any{"type": "item_completed", "item": map[string]any{"type": "AgentMessage", "id": ids.Hex(4),
			"content": []any{map[string]any{"type": "Text", "text": text}}}})
		return
	}
	f.event(map[string]any{"type": "agent_message", "message": text})
}

func (f *fake) text(turn, s string) {
	id := "msg_" + ids.Hex(3)
	f.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"type": "agentMessage", "id": id, "text": ""}})
	half := len(s) / 2
	for _, d := range []string{s[:half], s[half:]} {
		if d != "" {
			f.notify("item/agentMessage/delta", map[string]any{"turnId": turn, "itemId": id, "delta": d})
		}
	}
	f.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"type": "agentMessage", "id": id, "text": s}})
	f.agentRecord(s)
}

func (f *fake) command(turn, id, command string) {
	f.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"type": "commandExecution", "id": id,
		"command": command, "cwd": f.cwd, "status": "inProgress"}})
	args, _ := json.Marshal(map[string]any{"command": []string{"bash", "-lc", command}})
	f.record("response_item", map[string]any{"type": "function_call", "name": "shell", "arguments": string(args), "call_id": id})
}

func (f *fake) commandDone(turn, id, command, status, output string) {
	exit := 0
	if status != "completed" {
		exit = 1
	}
	f.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"type": "commandExecution", "id": id,
		"command": command, "cwd": f.cwd, "status": status, "aggregatedOutput": output, "exitCode": exit}})
	f.record("response_item", map[string]any{"type": "function_call_output", "call_id": id, "output": output})
}

func decision(r msg) string {
	var res struct {
		Decision any `json:"decision"`
	}
	_ = json.Unmarshal(r.Result, &res)
	return fmt.Sprint(res.Decision)
}

func (f *fake) turn(turn, prompt string) {
	f.event(map[string]any{"type": "task_started", "turn_id": turn, "model_context_window": 200000})
	f.userRecord(prompt)
	f.notify("turn/started", map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}})
	f.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"type": "userMessage", "id": ids.Hex(4)}})
	status, last := "completed", ""
	reply := func(s string) { f.text(turn, s); last = s }
	switch {
	case strings.Contains(prompt, "args"):
		reply(fmt.Sprintf("args: %s policy=%s sandbox=%s reviewer=%s turnSandbox=%s", strings.Join(os.Args[1:], " "),
			f.policy, f.sandbox, f.reviewer, f.turnBox))
	case strings.Contains(prompt, "run"):
		f.command(turn, "call_run", "rm -rf build")
		r := f.ask("item/commandExecution/requestApproval", map[string]any{"turnId": turn, "itemId": "call_run",
			"startedAtMs": time.Now().UnixMilli(), "reason": "needs to delete build", "command": "rm -rf build", "cwd": f.cwd,
			"availableDecisions": []any{"accept", "acceptForSession", "decline", "cancel"}})
		d := decision(r)
		if d == "accept" || d == "acceptForSession" {
			f.commandDone(turn, "call_run", "rm -rf build", "completed", "removed\n")
		} else {
			f.commandDone(turn, "call_run", "rm -rf build", "declined", "")
		}
		reply("decision: " + d)
	case strings.Contains(prompt, "edit"):
		f.notify("item/started", map[string]any{"turnId": turn, "item": map[string]any{"type": "fileChange", "id": "call_edit",
			"status": "inProgress", "changes": []any{map[string]any{"path": "notes.txt", "kind": map[string]any{"type": "add"}, "diff": "+hello\n"}}}})
		r := f.ask("item/fileChange/requestApproval", map[string]any{"turnId": turn, "itemId": "call_edit", "reason": "write notes"})
		f.notify("item/completed", map[string]any{"turnId": turn, "item": map[string]any{"type": "fileChange", "id": "call_edit",
			"status": "completed", "changes": []any{map[string]any{"path": "notes.txt", "kind": map[string]any{"type": "add"}, "diff": "+hello\n"}}}})
		reply("decision: " + decision(r))
	case strings.Contains(prompt, "ask"):
		r := f.ask("item/tool/requestUserInput", map[string]any{"turnId": turn, "itemId": "call_ask", "isBlocking": true,
			"questions": []any{map[string]any{"id": "drink", "header": "Beverage", "question": "Tea or coffee?", "isOther": true, "isSecret": false,
				"options": []any{map[string]any{"label": "Tea", "description": "hot"}, map[string]any{"label": "Coffee", "description": "strong"}}}}})
		var res struct {
			Answers map[string]struct {
				Answers []string `json:"answers"`
			} `json:"answers"`
		}
		_ = json.Unmarshal(r.Result, &res)
		reply("answer: " + strings.Join(res.Answers["drink"].Answers, ","))
	case strings.Contains(prompt, "plan"):
		f.notify("turn/plan/updated", map[string]any{"turnId": turn, "plan": []any{
			map[string]any{"step": "read", "status": "completed"}, map[string]any{"step": "write", "status": "inProgress"},
			map[string]any{"step": "test", "status": "pending"}}})
		reply("planned")
	case strings.Contains(prompt, "sleep"):
		f.command(turn, "call_sleep", "sleep 20")
		f.mu.Lock()
		stop := f.interrupt
		f.mu.Unlock()
		select {
		case <-stop:
		case <-time.After(20 * time.Second):
		}
		f.commandDone(turn, "call_sleep", "sleep 20", "failed", "")
		f.event(map[string]any{"type": "turn_aborted", "turn_id": turn, "reason": "interrupted"})
		f.notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": "interrupted", "error": nil}})
		return
	case strings.Contains(prompt, "fail"):
		f.notify("error", map[string]any{"turnId": turn, "willRetry": true, "error": map[string]any{"message": "stream disconnected"}})
		f.notify("error", map[string]any{"turnId": turn, "willRetry": false, "error": map[string]any{"message": "model unavailable"}})
		f.event(map[string]any{"type": "task_complete", "turn_id": turn, "last_agent_message": nil, "error": "model unavailable"})
		f.finish(turn, "failed", map[string]any{"message": "model unavailable"})
		return
	case strings.Contains(prompt, "oddreq"):
		r := f.ask("item/unknown/requestSomething", map[string]any{"turnId": turn, "itemId": "call_odd"})
		msg := ""
		if r.Error != nil {
			msg = r.Error.Message
		}
		reply("refused: " + msg)
	default:
		reply("echo: " + prompt)
	}
	f.notify("thread/tokenUsage/updated", map[string]any{"turnId": turn, "tokenUsage": map[string]any{
		"total": map[string]any{"inputTokens": 10 * f.turnN, "outputTokens": 5 * f.turnN}, "last": map[string]any{"inputTokens": 10, "outputTokens": 5}}})
	f.event(map[string]any{"type": "token_count", "info": map[string]any{
		"total_token_usage": map[string]any{"input_tokens": 10 * f.turnN, "output_tokens": 5 * f.turnN},
		"last_token_usage":  map[string]any{"input_tokens": 10, "output_tokens": 5}}})
	f.event(map[string]any{"type": "task_complete", "turn_id": turn, "last_agent_message": last, "duration_ms": 12})
	f.finish(turn, status, nil)
}

func (f *fake) finish(turn, status string, turnErr any) {
	f.mu.Lock()
	f.busy = false
	f.mu.Unlock()
	f.notify("turn/completed", map[string]any{"turn": map[string]any{"id": turn, "status": status, "error": turnErr}})
}
