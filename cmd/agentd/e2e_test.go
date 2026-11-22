package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/config"
	"github.com/prototux/agentd/internal/hooks"
	"github.com/prototux/agentd/internal/testutil/fakeclaude"
	"github.com/prototux/agentd/internal/testutil/fakepi"
)

func TestMain(m *testing.M) {
	switch os.Getenv(fakeclaude.Env) {
	case "claude":
		fakeclaude.Main()
	case "pi":
		fakepi.Main()
	}
	os.Exit(m.Run())
}

const testToken = "0123456789abcdef0123456789abcdef"

// e2e runs the whole server with this test binary as a scripted "claude" (no model is called).
func e2e(t *testing.T) (*httptest.Server, config.Settings) {
	t.Helper()
	root := t.TempDir()
	claudeHome := filepath.Join(root, ".claude")
	os.MkdirAll(filepath.Join(claudeHome, "sessions"), 0o700)
	t.Setenv(fakeclaude.Env, "claude") // inherited by the hosted processes only: TestMain already ran
	t.Setenv("FAKE_CLAUDE_HOME", claudeHome)
	s := config.Settings{
		Token: testToken, Port: 3457, Mode: config.ModeLoopback, DefaultProvider: "claude", Cwd: root,
		ClaudeHome: claudeHome, PiDir: filepath.Join(root, "pi"), ClaudeBin: os.Args[0], PiBin: os.Args[0],
		HostedIdle: time.Minute, HookWait: time.Second, HookSecretFile: filepath.Join(root, "hook-secret"),
	}
	st, err := build(s, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(st.handler)
	t.Cleanup(func() { ts.Close(); st.close() })
	return ts, s
}

func call(t *testing.T, ts *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// sse reads /events frames as {type, ...} maps.
type sse struct {
	resp *http.Response
	r    *bufio.Reader
}

func openSSE(t *testing.T, ts *httptest.Server, id string) *sse {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+"/api/events?needReplay=true&sessionId="+id, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("events: %v %v", err, resp)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return &sse{resp: resp, r: bufio.NewReader(resp.Body)}
}

// until reads frames until one of type typ and returns all frames read.
func (s *sse) until(t *testing.T, typ string) []map[string]any {
	t.Helper()
	var frames []map[string]any
	done := make(chan struct{})
	timer := time.AfterFunc(10*time.Second, func() { s.resp.Body.Close(); close(done) })
	defer timer.Stop()
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended before %s: %v (got %d frames)", typ, err, len(frames))
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &m) != nil {
			t.Fatalf("bad frame %q", line)
		}
		frames = append(frames, m)
		if m["type"] == typ {
			return frames
		}
	}
}

func TestEndToEndHostedClaude(t *testing.T) {
	ts, s := e2e(t)
	code, out := call(t, ts, "POST", "/api/prompt", `{"text":"say hi","provider":"claude","model":"haiku"}`)
	id, _ := out["sessionId"].(string)
	if code != 202 || out["ok"] != true || out["provider"] != "claude" || len(id) != 36 {
		t.Fatalf("prompt: %d %v", code, out)
	}
	ev := openSSE(t, ts, id)
	frames := ev.until(t, "result")
	var text strings.Builder
	for _, f := range frames {
		if f["type"] == "text_delta" {
			text.WriteString(f["text"].(string))
		}
	}
	res := frames[len(frames)-1]
	if frames[0]["type"] != "user_prompt" || text.String() != "echo: say hi" || res["success"] != true || res["costUsd"] != 0.01 || res["sessionId"] != id {
		t.Fatalf("text %q result %v (first %v)", text.String(), res, frames[0])
	}

	code, out = call(t, ts, "GET", "/api/status?sessionId="+id, "")
	if code != 200 || out["liveness"] != "hosted" || out["drive"] != "hosted" || out["canApprove"] != true {
		t.Fatalf("status %d %v", code, out)
	}
	if _, list := call(t, ts, "GET", "/api/sessions", ""); !strings.Contains(mustJSON(list), `"id":"`+id+`"`) {
		t.Fatalf("sessions %v", list)
	}

	// A permission round trip over HTTP; the global hook stays out of a hosted session's way.
	if code, _ := call(t, ts, "POST", "/api/prompt", `{"text":"run bash","sessionId":"`+id+`"}`); code != 202 {
		t.Fatal(code)
	}
	frames = ev.until(t, "permission_request")
	pr := frames[len(frames)-1]
	if pr["toolName"] != "Bash" || pr["detail"] != "touch b.txt" {
		t.Fatalf("%v", pr)
	}
	secret, _ := os.ReadFile(s.HookSecretFile)
	hbody := `{"session_id":"` + id + `","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"touch b.txt"}}`
	hreq, _ := http.NewRequest("POST", ts.URL+hooks.Path, strings.NewReader(hbody))
	sig, _ := hooks.Sign(strings.TrimSpace(string(secret)), []byte(hbody))
	hreq.Header.Set(hooks.Header, sig)
	hresp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		t.Fatal(err)
	}
	hb, _ := io.ReadAll(hresp.Body)
	hresp.Body.Close()
	if string(hb) != "{}" {
		t.Fatalf("hook for a hosted session answered %s", hb)
	}
	if code, out := call(t, ts, "POST", "/api/permission-response", `{"sessionId":"`+id+`","decision":"sometimes"}`); code != 400 {
		t.Fatalf("bad decision: %d %v", code, out)
	}
	if code, out := call(t, ts, "POST", "/api/permission-response", `{"sessionId":"`+id+`","decision":"allow"}`); code != 200 || out["ok"] != true {
		t.Fatalf("%d %v", code, out)
	}
	frames = ev.until(t, "result")
	if r := frames[len(frames)-1]; r["text"] != "ran" {
		t.Fatalf("%v", r)
	}
	var sawResult bool
	for _, f := range frames {
		if f["type"] == "permission_result" && f["decision"] == "allowed" {
			sawResult = true
		}
	}
	if !sawResult {
		t.Fatal("no permission_result")
	}

	// Question, then interrupt.
	call(t, ts, "POST", "/api/prompt", `{"text":"ask me","sessionId":"`+id+`"}`)
	ev.until(t, "user_question")
	if code, out := call(t, ts, "POST", "/api/question-response", `{"sessionId":"`+id+`","answer":"{\"Tea or coffee?\":\"Tea\"}"}`); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if r := last(ev.until(t, "result")); r["text"] != "answer: Tea" {
		t.Fatalf("%v", r)
	}
	call(t, ts, "POST", "/api/prompt", `{"text":"sleep","sessionId":"`+id+`"}`)
	ev.until(t, "tool_start")
	if code, _ := call(t, ts, "POST", "/api/interrupt", `{"sessionId":"`+id+`"}`); code != 200 {
		t.Fatal(code)
	}
	if r := last(ev.until(t, "result")); r["success"] != false || r["text"] != "Interrupted by user" {
		t.Fatalf("%v", r)
	}
}

func TestEndToEndHostedPi(t *testing.T) {
	ts, _ := e2e(t)
	t.Setenv(fakeclaude.Env, "pi")
	code, out := call(t, ts, "POST", "/api/prompt", `{"text":"hello pi","provider":"pi"}`)
	id, _ := out["sessionId"].(string)
	if code != 202 || out["provider"] != "pi" || id == "" {
		t.Fatalf("%d %v", code, out)
	}
	if r := last(openSSE(t, ts, id).until(t, "result")); r["text"] != "echo: hello pi" || r["provider"] != "pi" {
		t.Fatalf("%v", r)
	}
}

func TestEndToEndTerminalWithoutMethod(t *testing.T) {
	ts, s := e2e(t)
	// A terminal session (this test process, in the registry) with no tmux pane, no inbox, no hooks.
	pid := os.Getpid()
	start := procStart(t, pid)
	reg := `{"pid":` + itoa(pid) + `,"sessionId":"term-1","cwd":"/work","procStart":"` + start + `","status":"idle","updatedAt":1}`
	os.WriteFile(filepath.Join(s.ClaudeHome, "sessions", itoa(pid)+".json"), []byte(reg), 0o600)
	t.Setenv("TMUX_TMPDIR", t.TempDir()) // no tmux server here, whatever runs on the machine
	code, out := call(t, ts, "POST", "/api/prompt", `{"text":"hi","sessionId":"term-1"}`)
	if code != 409 || out["code"] != "session_live" {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := call(t, ts, "POST", "/api/permission-response", `{"sessionId":"term-1","decision":"allow"}`); code != 400 || out["error"] != "No permission pending" {
		t.Fatalf("%d %v", code, out)
	}
}

func last(frames []map[string]any) map[string]any { return frames[len(frames)-1] }

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
