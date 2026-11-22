// Package fakepi is a scripted stand-in for "pi --mode rpc", for tests: no model runs. Its events
// follow testdata/pi/rpc-fake-model.jsonl (docs/server-protocols.md §7). A test binary becomes the fake
// when TestMain calls Main with AGENTD_FAKE=pi. Prompts pick the script:
//
//	contains "args"     "args: <its command line arguments>"
//	contains "gate"     the agentd approval extension's confirm for bash, then "confirmed: <bool>"
//	contains "confirm"  an extension confirm dialog, then "confirmed: <bool>"
//	contains "pick"     an extension select dialog, then "picked: <value>"
//	contains "mcp"      the approval extension's confirm for an MCP tool (input as JSON), then "confirmed: <bool>"
//	contains "exterr"   an extension_error from the -e extension, then waits to be killed
//	contains "sleep"    a bash tool call that runs until abort
//	otherwise           "echo: <prompt>"
//
// It writes the session file under $PI_CODING_AGENT_DIR/sessions like pi does. Started with -e, it sets
// the approval extension's status on startup as the real extension does, unless AGENTD_FAKE_PI_GATE is
// "off" (an extension pi did not load).
package fakepi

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

type fake struct {
	id, cwd string
	ext     string // the -e path
	out     *json.Encoder
	in      chan map[string]any
	file    *os.File
	last    string
}

// Main runs the fake and exits.
func Main() {
	f := &fake{out: json.NewEncoder(os.Stdout), in: make(chan map[string]any, 16)}
	f.cwd, _ = os.Getwd()
	args := os.Args[1:]
	var session string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--session-id":
			f.id = args[i+1]
		case "--session":
			session = args[i+1]
		case "-e":
			f.ext = args[i+1]
		}
	}
	if session != "" {
		base := strings.TrimSuffix(filepath.Base(session), ".jsonl")
		f.id = base[strings.LastIndexByte(base, '_')+1:]
		f.file, _ = os.OpenFile(session, os.O_APPEND|os.O_WRONLY, 0o644)
	} else {
		dir := filepath.Join(os.Getenv("PI_CODING_AGENT_DIR"), "sessions", "--"+strings.ReplaceAll(strings.TrimPrefix(f.cwd, "/"), "/", "-")+"--")
		_ = os.MkdirAll(dir, 0o755)
		name := strings.ReplaceAll(time.Now().UTC().Format("2006-01-02T15-04-05.000Z"), ".", "-") + "_" + f.id + ".jsonl"
		f.file, _ = os.Create(filepath.Join(dir, name))
		f.entry(map[string]any{"type": "session", "version": 3, "id": f.id, "cwd": f.cwd})
	}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var m map[string]any
			if json.Unmarshal(sc.Bytes(), &m) == nil {
				f.in <- m
			}
		}
		close(f.in)
	}()
	if f.ext != "" && os.Getenv("AGENTD_FAKE_PI_GATE") != "off" {
		f.emit(map[string]any{"type": "extension_ui_request", "id": ids.UUID(), "method": "setStatus", "statusKey": "agentd-approval", "statusText": "on"})
	}
	for cmd := range f.in {
		switch cmd["type"] {
		case "prompt":
			f.respond(cmd, map[string]any{"disposition": "started"})
			text, _ := cmd["message"].(string)
			f.turn(text)
		case "abort":
			f.respond(cmd, nil)
		case "get_state":
			f.respond(cmd, map[string]any{"sessionId": f.id, "isStreaming": false})
		}
	}
	os.Exit(0)
}

func (f *fake) emit(v any) { _ = f.out.Encode(v) }

func (f *fake) respond(cmd map[string]any, data any) {
	r := map[string]any{"id": cmd["id"], "type": "response", "command": cmd["type"], "success": true}
	if data != nil {
		r["data"] = data
	}
	f.emit(r)
}

func (f *fake) entry(e map[string]any) {
	if f.file == nil {
		return
	}
	if _, ok := e["id"]; !ok {
		e["id"] = ids.Hex(4)
	}
	e["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
	b, _ := json.Marshal(e)
	_, _ = f.file.Write(append(b, '\n'))
}

var usage = map[string]any{"input": 10, "output": 5, "cacheRead": 0, "cacheWrite": 0, "cost": map[string]any{"total": 0.002}}

func (f *fake) text(s string) {
	f.emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_start", "contentIndex": 0}})
	f.emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_delta", "contentIndex": 0, "delta": s}})
	f.emit(map[string]any{"type": "message_update", "assistantMessageEvent": map[string]any{"type": "text_end", "contentIndex": 0}})
	msg := map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": s}}, "usage": usage, "stopReason": "stop"}
	f.entry(map[string]any{"type": "message", "message": msg})
	f.emit(map[string]any{"type": "turn_end", "message": msg, "toolResults": []any{}})
}

// dialog sends an extension UI request and waits for its response.
func (f *fake) dialog(req map[string]any) map[string]any {
	id := ids.UUID()
	req["type"], req["id"] = "extension_ui_request", id
	f.emit(req)
	for m := range f.in {
		if m["type"] == "extension_ui_response" && m["id"] == id {
			return m
		}
	}
	return nil
}

func (f *fake) turn(prompt string) {
	f.entry(map[string]any{"type": "message", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": prompt}}}})
	f.emit(map[string]any{"type": "agent_start"})
	f.emit(map[string]any{"type": "turn_start"})
	aborted := false
	switch {
	case strings.Contains(prompt, "args"):
		f.text("args: " + strings.Join(os.Args[1:], " "))
	case strings.Contains(prompt, "gate"):
		r := f.dialog(map[string]any{"method": "confirm", "title": "bash", "message": "rm -rf build"})
		f.text(fmt.Sprintf("confirmed: %v", r["confirmed"]))
	case strings.Contains(prompt, "mcp"):
		r := f.dialog(map[string]any{"method": "confirm", "title": "mcp__fs__write_file", "message": `{"path":"notes.txt","content":"x"}`})
		f.text(fmt.Sprintf("confirmed: %v", r["confirmed"]))
	case strings.Contains(prompt, "exterr"):
		f.emit(map[string]any{"type": "extension_error", "extensionPath": f.ext, "event": "tool_call", "error": "boom"})
		for range f.in { // the real pi goes on; agentd ends it
		}
	case strings.Contains(prompt, "confirm"):
		r := f.dialog(map[string]any{"method": "confirm", "title": "Allow bash?", "message": "echo hi", "timeout": 60000})
		f.text(fmt.Sprintf("confirmed: %v", r["confirmed"]))
	case strings.Contains(prompt, "pick"):
		r := f.dialog(map[string]any{"method": "select", "title": "Which one?", "options": []string{"red", "blue"}})
		f.text(fmt.Sprintf("picked: %v", r["value"]))
	case strings.Contains(prompt, "sleep"):
		f.emit(map[string]any{"type": "tool_execution_start", "toolCallId": "call_1", "toolName": "bash", "args": map[string]any{"command": "sleep 20"}})
		for m := range f.in {
			if m["type"] == "abort" {
				f.emit(map[string]any{"type": "tool_execution_end", "toolCallId": "call_1", "toolName": "bash",
					"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "Command aborted"}}}, "isError": true})
				f.emit(map[string]any{"type": "turn_end", "message": map[string]any{"role": "assistant", "content": []any{},
					"stopReason": "error", "errorMessage": "This operation was aborted"}})
				defer f.respond(m, nil)
				break
			}
		}
		aborted = true
	default:
		f.text("echo: " + prompt)
	}
	f.emit(map[string]any{"type": "agent_end"})
	f.emit(map[string]any{"type": "agent_settled", "aborted": aborted})
}
