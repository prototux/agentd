// Package fakeclaude is a scripted stand-in for "claude -p --input-format stream-json
// --output-format stream-json ... --permission-prompt-tool stdio", for tests: no model runs. Its
// output follows the shapes captured in testdata/claude/stream-json (docs/server-protocols.md §2).
//
// A test binary becomes the fake when its TestMain calls Main with AGENTD_FAKE=claude set; tests start
// it as the "claude" executable with that variable in the environment. Prompts pick the script:
//
//	contains "ask"   AskUserQuestion through can_use_tool, then "answer: <answer>"
//	contains "bash"  a Bash call through can_use_tool, then "ran" or "denied"
//	contains "sleep" a Bash call that runs until an interrupt control request
//	otherwise        "echo: <prompt>"
//
// With FAKE_CLAUDE_HOME set it writes a transcript under <home>/projects like Claude Code does.
package fakeclaude

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/ids"
)

// Env is the variable that turns a test binary into the fake.
const Env = "AGENTD_FAKE"

type fake struct {
	id, cwd, model string
	out            *json.Encoder
	in             chan map[string]any
	transcript     *os.File
	cost           float64
	seq            int
}

// Main runs the fake and exits.
func Main() {
	f := &fake{out: json.NewEncoder(os.Stdout), in: make(chan map[string]any, 16), model: "claude-fake-1"}
	f.cwd, _ = os.Getwd()
	args := os.Args[1:]
	var resume string
	fork := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--session-id":
			f.id = args[i+1]
		case "--resume":
			resume = args[i+1]
		case "--fork-session":
			fork = true
		case "--model":
			f.model = args[i+1]
		}
	}
	switch {
	case resume != "" && fork:
		f.id = ids.UUID()
	case resume != "":
		f.id = resume
	}
	if f.id == "" {
		fmt.Fprintln(os.Stderr, "fakeclaude: no session id")
		os.Exit(1)
	}
	f.openTranscript(resume, fork)
	go f.readStdin()
	if resume != "" {
		// Seen in the spike: a stale background-task result before any prompt.
		f.cost += 0.5
		f.emit(map[string]any{"type": "result", "subtype": "success", "num_turns": 0, "result": "", "is_error": false,
			"total_cost_usd": f.cost, "origin": map[string]string{"kind": "task-notification"}, "session_id": f.id})
	}
	for msg := range f.in {
		switch msg["type"] {
		case "user":
			m, _ := msg["message"].(map[string]any)
			text, _ := m["content"].(string)
			f.turn(text)
		case "control_request":
			f.ack(msg) // an interrupt while idle
		}
	}
	os.Exit(0)
}

func (f *fake) readStdin() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) == nil {
			f.in <- m
		}
	}
	close(f.in)
}

func (f *fake) emit(v any) { _ = f.out.Encode(v) }

func (f *fake) ack(req map[string]any) {
	f.emit(map[string]any{"type": "control_response", "response": map[string]any{
		"subtype": "success", "request_id": req["request_id"], "response": map[string]any{"still_queued": []any{}}}})
}

func (f *fake) openTranscript(resume string, fork bool) {
	home := os.Getenv("FAKE_CLAUDE_HOME")
	if home == "" {
		return
	}
	dir := filepath.Join(home, "projects", projectDir(f.cwd))
	_ = os.MkdirAll(dir, 0o755)
	var history []byte
	if fork {
		history, _ = os.ReadFile(filepath.Join(dir, resume+".jsonl"))
	}
	t, err := os.OpenFile(filepath.Join(dir, f.id+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	f.transcript = t
	for _, line := range strings.Split(strings.TrimSpace(string(history)), "\n") {
		var r map[string]any
		if json.Unmarshal([]byte(line), &r) == nil {
			r["sessionId"] = f.id
			f.record(r)
		}
	}
}

func (f *fake) record(r map[string]any) {
	if f.transcript == nil {
		return
	}
	r["sessionId"], r["cwd"] = f.id, f.cwd
	if _, ok := r["timestamp"]; !ok {
		r["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	b, _ := json.Marshal(r)
	_, _ = f.transcript.Write(append(b, '\n'))
}

func projectDir(cwd string) string {
	b := []byte(cwd)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			b[i] = '-'
		}
	}
	return string(b)
}

func (f *fake) messageID() string {
	f.seq++
	return fmt.Sprintf("msg_fake_%d", f.seq)
}

var usage = map[string]int{"input_tokens": 10, "cache_creation_input_tokens": 100, "cache_read_input_tokens": 0, "output_tokens": 5}

func (f *fake) assistant(msgID string, block map[string]any) {
	msg := map[string]any{"model": f.model, "id": msgID, "type": "message", "role": "assistant", "content": []any{block}, "usage": usage}
	f.emit(map[string]any{"type": "assistant", "message": msg, "parent_tool_use_id": nil, "session_id": f.id, "uuid": ids.UUID()})
	f.record(map[string]any{"type": "assistant", "message": msg, "uuid": ids.UUID()})
}

func (f *fake) stream(ev map[string]any) {
	f.emit(map[string]any{"type": "stream_event", "event": ev, "session_id": f.id, "parent_tool_use_id": nil, "uuid": ids.UUID()})
}

// text streams one text block in two deltas and repeats it as an assistant record.
func (f *fake) text(s string) {
	id := f.messageID()
	f.stream(map[string]any{"type": "message_start", "message": map[string]any{"id": id, "model": f.model}})
	f.stream(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
	f.stream(map[string]any{"type": "content_block_stop", "index": 0})
	f.stream(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text", "text": ""}})
	half := len(s) / 2
	for _, part := range []string{s[:half], s[half:]} {
		f.stream(map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": part}})
	}
	f.stream(map[string]any{"type": "content_block_stop", "index": 1})
	f.assistant(id, map[string]any{"type": "thinking", "thinking": "", "signature": "x"})
	f.assistant(id, map[string]any{"type": "text", "text": s})
	f.stream(map[string]any{"type": "message_stop"})
}

func (f *fake) toolUse(name string, input map[string]any) string {
	id := f.messageID()
	toolID := "toolu_" + ids.Hex(8)
	f.stream(map[string]any{"type": "message_start", "message": map[string]any{"id": id}})
	f.stream(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": toolID, "name": name}})
	f.stream(map[string]any{"type": "content_block_stop", "index": 0})
	f.assistant(id, map[string]any{"type": "tool_use", "id": toolID, "name": name, "input": input})
	return toolID
}

func (f *fake) toolResult(toolID, content string, isError bool) {
	msg := map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": toolID, "content": content, "is_error": isError}}}
	f.emit(map[string]any{"type": "user", "message": msg, "parent_tool_use_id": nil, "session_id": f.id, "uuid": ids.UUID()})
	f.record(map[string]any{"type": "user", "message": msg, "uuid": ids.UUID()})
}

// canUseTool asks the permission host and waits for its answer (interrupts are acknowledged and end
// the wait with nil).
func (f *fake) canUseTool(name string, input map[string]any, toolID string, extra map[string]any) map[string]any {
	reqID := ids.UUID()
	req := map[string]any{"subtype": "can_use_tool", "tool_name": name, "display_name": name, "input": input, "tool_use_id": toolID}
	for k, v := range extra {
		req[k] = v
	}
	f.emit(map[string]any{"type": "control_request", "request_id": reqID, "request": req})
	for msg := range f.in {
		switch msg["type"] {
		case "control_response":
			resp, _ := msg["response"].(map[string]any)
			if resp["request_id"] == reqID {
				r, _ := resp["response"].(map[string]any)
				return r
			}
		case "control_request":
			f.ack(msg)
			f.emit(map[string]any{"type": "control_cancel_request", "request_id": reqID})
			return nil
		}
	}
	return nil
}

func (f *fake) result(text string, isError bool, subtype, reason string, turns int) {
	f.cost += 0.01
	f.emit(map[string]any{"type": "result", "subtype": subtype, "is_error": isError, "result": text, "num_turns": turns,
		"duration_ms": 1234, "total_cost_usd": f.cost, "usage": usage, "terminal_reason": reason, "session_id": f.id})
}

func (f *fake) turn(prompt string) {
	f.record(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": prompt}, "uuid": ids.UUID(),
		"origin": map[string]string{"kind": "sdk"}})
	f.emit(map[string]any{"type": "system", "subtype": "init", "session_id": f.id, "model": f.model, "cwd": f.cwd,
		"tools": []string{"Bash", "AskUserQuestion", "TaskCreate"}, "permissionMode": "default"})
	switch {
	case strings.Contains(prompt, "ask"):
		input := map[string]any{"questions": []any{map[string]any{"question": "Tea or coffee?", "header": "Beverage",
			"options": []any{map[string]any{"label": "Tea"}, map[string]any{"label": "Coffee"}}, "multiSelect": false}}}
		toolID := f.toolUse("AskUserQuestion", input)
		resp := f.canUseTool("AskUserQuestion", input, toolID, map[string]any{"requires_user_interaction": true})
		answer := ""
		if up, ok := resp["updatedInput"].(map[string]any); ok {
			if ans, ok := up["answers"].(map[string]any); ok {
				answer, _ = ans["Tea or coffee?"].(string)
			}
		}
		f.toolResult(toolID, fmt.Sprintf("Your questions have been answered: %q=%q", "Tea or coffee?", answer), false)
		f.text("answer: " + answer)
		f.result("answer: "+answer, false, "success", "completed", 2)
	case strings.Contains(prompt, "bash"):
		input := map[string]any{"command": "touch b.txt", "description": "Create file b.txt"}
		toolID := f.toolUse("Bash", input)
		resp := f.canUseTool("Bash", input, toolID, map[string]any{"description": "Create file b.txt",
			"permission_suggestions": []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "localSettings",
				"rules": []any{map[string]any{"toolName": "Bash", "ruleContent": "touch b.txt"}}}}})
		if resp["behavior"] == "allow" {
			f.toolResult(toolID, "", false)
			f.text("ran")
			f.result("ran", false, "success", "completed", 2)
		} else {
			msg, _ := resp["message"].(string)
			f.toolResult(toolID, msg, true)
			f.text("denied")
			f.result("denied", false, "success", "completed", 2)
		}
	case strings.Contains(prompt, "sleep"):
		toolID := f.toolUse("Bash", map[string]any{"command": "sleep 20"})
		for msg := range f.in {
			if msg["type"] == "control_request" {
				f.ack(msg)
				break
			}
		}
		f.toolResult(toolID, "The user doesn't want to proceed with this tool use.", true)
		f.result("", true, "error_during_execution", "aborted_tools", 2)
	default:
		f.text("echo: " + prompt)
		f.result("echo: "+prompt, false, "success", "completed", 1)
	}
}
