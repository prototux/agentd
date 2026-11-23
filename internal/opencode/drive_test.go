package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
	"github.com/prototux/agentd/internal/testutil/fakeopencode"
)

func lastRequest(t *testing.T, f *fakeopencode.Server, method, path string) fakeopencode.Request {
	t.Helper()
	reqs := f.Requests()
	for i := len(reqs) - 1; i >= 0; i-- {
		if reqs[i].Method == method && reqs[i].Path == path {
			return reqs[i]
		}
	}
	t.Fatalf("no %s %s", method, path)
	return fakeopencode.Request{}
}

func newSession(t *testing.T, e *env, text string, extra ...func(*provider.PromptRequest)) string {
	t.Helper()
	req := provider.PromptRequest{Text: text, Cwd: t.TempDir()}
	for _, x := range extra {
		x(&req)
	}
	id, err := e.a.Prompt(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "ses_") {
		t.Fatalf("id %q", id)
	}
	return id
}

func TestPromptNewSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	cwd := t.TempDir()
	id, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", Cwd: cwd, Model: "anthropic/claude-sonnet-5-5#high"})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Location    struct{ Directory string } `json:"location"`
		Model       map[string]string          `json:"model"`
		Permissions []map[string]string        `json:"permissions"`
	}
	_ = json.Unmarshal(lastRequest(t, e.fake, "POST", "/api/session").Body, &body)
	if body.Location.Directory != cwd || body.Model["id"] != "claude-sonnet-5-5" || body.Model["providerID"] != "anthropic" || body.Model["variant"] != "high" {
		t.Fatalf("create body %+v", body)
	}
	// opencode's default agent allows everything (§6): agentd's sessions ask before commands and edits.
	asks := map[string]bool{}
	for _, r := range body.Permissions {
		if r["resource"] == "*" && r["effect"] == "ask" {
			asks[r["action"]] = true
		}
	}
	if !asks["shell"] || !asks["edit"] || !asks["external_directory"] {
		t.Fatalf("create permissions %+v", body.Permissions)
	}
	msgs := until(t, e.h, id, is[event.Result], 1)
	if got := types(msgs); got != "user_prompt status:busy status:think_start status:think_end text_delta result status:idle" {
		t.Fatalf("%s", got)
	}
	if r := last[event.Result](t, msgs); !r.Success || r.Text != "echo: hello" || *r.CostUsd != 0.001 || *r.InputTokens != 10 {
		t.Fatalf("%+v", r)
	}
	s, ok, _ := e.a.Lookup(ctx, id)
	if !ok || s.Cwd != cwd || s.Liveness != provider.Hosted {
		t.Fatalf("%+v", s)
	}
	// The same session again, through its server.
	if got, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "again", SessionID: id}); err != nil || got != id {
		t.Fatalf("%v %v", got, err)
	}
	if r := last[event.Result](t, until(t, e.h, id, is[event.Result], 2)); r.Text != "echo: again" {
		t.Fatalf("%+v", r)
	}

	var bad provider.RequestError
	for _, req := range []provider.PromptRequest{
		{Text: "x", Cwd: "relative"},
		{Text: "x", Cwd: cwd, Model: "no-provider"},
		{Text: "x", SessionID: id, Model: "a/b"},
	} {
		if _, err := e.a.Prompt(ctx, req); !errors.As(err, &bad) {
			t.Errorf("%+v: %v", req, err)
		}
	}
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: id, Drive: provider.DriveInbox}); !errors.As(err, &conflict) {
		t.Errorf("inbox: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: "ses_missing"}); !errors.Is(err, provider.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
}

// TestNoServer: without the shared service and without opencode installed, a new prompt is a 501.
func TestNoServer(t *testing.T) {
	e := newEnv(t)
	os.Remove(filepath.Join(e.state, "service.json"))
	_, err := e.a.Prompt(context.Background(), provider.PromptRequest{Text: "x", Cwd: t.TempDir()})
	if !errors.Is(err, provider.ErrNotImplemented) || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("%v", err)
	}
	var conflict provider.ConflictError
	if err := e.a.Interrupt(context.Background(), fixtureID); !errors.Is(err, provider.ErrNotFound) && !errors.As(err, &conflict) {
		t.Fatalf("interrupt: %v", err)
	}
}

func waitRequest[T event.Message](t *testing.T, e *env, id string) T {
	t.Helper()
	return last[T](t, until(t, e.h, id, is[T], 1))
}

func TestPermissionRoundTrip(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct{ decision, want string }{
		{approval.Allow, "decision: once"}, {approval.AllowAlways, "decision: always"}, {approval.Deny, "decision: reject"},
	} {
		id := newSession(t, e, "run it")
		pr := waitRequest[event.PermissionRequest](t, e, id)
		if pr.ToolName != "shell" || pr.Detail != "echo hi" || !strings.HasPrefix(pr.ToolUseID, "call_") || len(pr.Options) != 3 {
			t.Fatalf("%+v", pr)
		}
		if s, _, _ := e.a.Lookup(context.Background(), id); s.Status != event.SessionAwaiting {
			t.Fatalf("status %s", s.Status)
		}
		if err := e.a.Permission(context.Background(), id, pr.ToolUseID, c.decision); err != nil {
			t.Fatal(err)
		}
		if r := last[event.Result](t, until(t, e.h, id, is[event.Result], 1)); r.Text != c.want {
			t.Fatalf("%s: %+v", c.decision, r)
		}
	}
}

// TestAnsweredElsewhere: a TUI answers first; the phone's card closes.
func TestAnsweredElsewhere(t *testing.T) {
	e := newEnv(t)
	id := newSession(t, e, "run")
	waitRequest[event.PermissionRequest](t, e, id)
	pending := e.fake.Pending(id)
	if len(pending) != 1 || !e.fake.Answer(pending[0], map[string]any{"decision": "once"}) {
		t.Fatalf("pending %v", pending)
	}
	msgs := until(t, e.h, id, is[event.Result], 1)
	if pr := last[event.PermissionResult](t, msgs); pr.Decision != approval.Expired {
		t.Fatalf("%+v", pr)
	}
	if r := last[event.Result](t, msgs); r.Text != "decision: once" {
		t.Fatalf("%+v", r)
	}
	if err := e.a.Permission(context.Background(), id, "", approval.Allow); err == nil {
		t.Fatal("answered a closed request")
	}
}

func TestApprovalTimeout(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.ApprovalTimeout = 50 * time.Millisecond })
	id := newSession(t, e, "run")
	r := last[event.Result](t, until(t, e.h, id, is[event.Result], 1))
	if r.Text != "decision: reject message: "+approval.TimeoutMessage(50*time.Millisecond) {
		t.Fatalf("%+v", r)
	}
	id = newSession(t, e, "ask")
	r = last[event.Result](t, until(t, e.h, id, is[event.Result], 1))
	if r.Text != "dismissed: "+approval.TimeoutMessage(50*time.Millisecond) {
		t.Fatalf("%+v", r)
	}
}

func TestQuestion(t *testing.T) {
	e := newEnv(t)
	id := newSession(t, e, "ask me")
	q := waitRequest[event.UserQuestion](t, e, id)
	if len(q.Questions) != 2 || q.Questions[0].Question != "Tea or coffee?" || q.Questions[0].Header != "Drink" ||
		q.Questions[0].MultiSelect || !q.Questions[1].MultiSelect || len(q.Questions[1].Options) != 3 || !strings.HasPrefix(q.ToolUseID, "call_") {
		t.Fatalf("%+v", q)
	}
	err := e.a.Question(context.Background(), id, q.ToolUseID, map[string]string{"Tea or coffee?": "Coffee", "Snacks": "Apple, Cake"})
	if err != nil {
		t.Fatal(err)
	}
	r := last[event.Result](t, until(t, e.h, id, is[event.Result], 1))
	if r.Text != `answer: {"q0":"Coffee","q1":["a","c"]}` {
		t.Fatalf("%+v", r)
	}
}

func TestInterruptAndFork(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	id := newSession(t, e, "sleep")
	until(t, e.h, id, is[event.ToolStart], 1)
	if err := e.a.Interrupt(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := last[event.Result](t, until(t, e.h, id, is[event.Result], 1)); r.Success || r.Text != "Interrupted by user" {
		t.Fatalf("%+v", r)
	}
	var bad provider.RequestError
	if err := e.a.Interrupt(ctx, id); !errors.As(err, &bad) {
		t.Fatalf("idle interrupt: %v", err)
	}
	fork, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hi", SessionID: id, Fork: true})
	if err != nil || fork == id || !ours(fork) {
		t.Fatalf("fork %v %v", fork, err)
	}
	if r := last[event.Result](t, until(t, e.h, fork, is[event.Result], 1)); r.Text != "echo: hi" {
		t.Fatalf("%+v", r)
	}
}

// TestReconcile: a request asked while agentd was not listening is found from the session's pending list.
func TestReconcile(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Broker = nil })
	id := newSession(t, e, "run")
	for deadline := time.Now().Add(5 * time.Second); len(e.fake.Pending(id)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no pending request")
		}
	}
	// A second adapter with a broker joins now: the asked event is gone, the pending list is not.
	e2 := &env{fake: e.fake, state: e.state, proc: e.proc}
	e2.attach(t)
	pr := waitRequest[event.PermissionRequest](t, e2, id)
	if err := e2.a.Permission(context.Background(), id, pr.ToolUseID, approval.Allow); err != nil {
		t.Fatal(err)
	}
	if r := last[event.Result](t, until(t, e2.h, id, is[event.Result], 1)); r.Text != "decision: once" {
		t.Fatalf("%+v", r)
	}
}

// TestOwnServer: with no shared service, a prompt starts agentd's own server (this test binary as the
// fake "opencode serve --stdio"), which ends with Close.
func TestOwnServer(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *Options) { o.Bin, o.HostEnv = os.Args[0], []string{"AGENTD_FAKE=opencode"} })
	os.Remove(filepath.Join(e.state, "service.json"))
	if got, _ := e.a.Discover(ctx, provider.ListOptions{}); len(got) != 0 {
		t.Fatalf("listed without a server: %v", got) // and no server is started for a listing
	}
	if e.a.ownPID() != 0 {
		t.Fatal("server started by a listing")
	}
	id := newSession(t, e, "run")
	pid := e.a.ownPID()
	if pid <= 0 {
		t.Fatal("no own server")
	}
	pr := waitRequest[event.PermissionRequest](t, e, id)
	if err := e.a.Permission(ctx, id, pr.ToolUseID, approval.Allow); err != nil {
		t.Fatal(err)
	}
	if r := last[event.Result](t, until(t, e.h, id, is[event.Result], 1)); r.Text != "decision: once" {
		t.Fatalf("%+v", r)
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{}); len(got) != 1 || got[0].ID != id || got[0].Liveness != provider.Hosted {
		t.Fatalf("%+v", got)
	}
	e.a.Close(2 * time.Second)
	if err := syscallAlive(pid); err == nil {
		t.Fatalf("own server %d still running after Close", pid)
	}
}

// syscallAlive is nil while pid runs (signal 0).
func syscallAlive(pid int) error { return syscall.Kill(pid, 0) }

func TestOwnServerIdle(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.Bin, o.HostEnv, o.IdleTimeout = os.Args[0], []string{"AGENTD_FAKE=opencode"}, 100*time.Millisecond
	})
	os.Remove(filepath.Join(e.state, "service.json"))
	id := newSession(t, e, "hello")
	until(t, e.h, id, is[event.Result], 1)
	e.h.Close() // nobody follows it any more
	for deadline := time.Now().Add(10 * time.Second); e.a.ownPID() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("own server not ended when idle")
		}
	}
}

func TestOwnServerV1Refused(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.Bin, o.HostEnv = os.Args[0], []string{"AGENTD_FAKE=opencode", "AGENTD_FAKE_OPENCODE_VERSION=1.19.6"}
	})
	os.Remove(filepath.Join(e.state, "service.json"))
	_, err := e.a.Prompt(context.Background(), provider.PromptRequest{Text: "x", Cwd: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "not V2") || e.a.ownPID() != 0 {
		t.Fatalf("%v", err)
	}
}

// TestQueuedPrompt: a prompt queued in a TUI during a turn (Ctrl+X Enter, delivery "queue") is the next
// turn's prompt once delivered; one deleted before that never shows.
func TestQueuedPrompt(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	id := newSession(t, e, "run it")
	pr := waitRequest[event.PermissionRequest](t, e, id)
	e.fake.Prompt(id, "afterwards", "queue")
	if dropped := e.fake.Prompt(id, "never mind", "queue"); !e.fake.CancelInbox(id, dropped) {
		t.Fatal("not queued")
	}
	if err := e.a.Permission(ctx, id, pr.ToolUseID, approval.Allow); err != nil {
		t.Fatal(err)
	}
	msgs := until(t, e.h, id, is[event.Result], 2)
	var prompts []string
	firstResult, secondPrompt := -1, -1
	for i, m := range msgs {
		switch v := m.(type) {
		case event.UserPrompt:
			prompts = append(prompts, v.Text)
			if len(prompts) == 2 {
				secondPrompt = i
			}
		case event.Result:
			if firstResult < 0 {
				firstResult = i
			}
		}
	}
	if strings.Join(prompts, "|") != "run it|afterwards" || secondPrompt < firstResult {
		t.Fatalf("prompts %q, second at %d, first result at %d: %s", prompts, secondPrompt, firstResult, types(msgs))
	}
	if r := last[event.Result](t, msgs); r.Text != "echo: afterwards" {
		t.Fatalf("%+v", r)
	}
}

// TestApprovalTimeoutInTUISession: a session agentd never prompted (the owner drives it from an opencode
// TUI) keeps its permission request when the phone's card expires; agentd does not reject it.
func TestApprovalTimeoutInTUISession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *Options) { o.ApprovalTimeout = 50 * time.Millisecond })
	e.addFixtures(t)
	if _, err := e.a.Discover(ctx, provider.ListOptions{}); err != nil { // uses the service: its watcher starts
		t.Fatal(err)
	}
	e.fake.Prompt(fixtureID, "run", "")
	if pr := last[event.PermissionResult](t, until(t, e.h, fixtureID, is[event.PermissionResult], 1)); pr.Decision != approval.Expired {
		t.Fatalf("%+v", pr)
	}
	time.Sleep(200 * time.Millisecond) // a reply, if any, would be sent right after the expiry
	for _, r := range e.fake.Requests() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/reply") {
			t.Fatalf("agentd answered the TUI's request: %s %s", r.Path, r.Body)
		}
	}
	pending := e.fake.Pending(fixtureID)
	if len(pending) != 1 || !e.fake.Answer(pending[0], map[string]any{"decision": "once"}) {
		t.Fatalf("pending %v", pending)
	}
	if r := last[event.Result](t, until(t, e.h, fixtureID, is[event.Result], 3)); r.Text != "decision: once" {
		t.Fatalf("%+v", r)
	}
}

// TestOwnServerHandsOver: a session on agentd's own server is not driven while the shared service is up
// too (two servers on one database could run it), and the own server ends once its turn is done.
func TestOwnServerHandsOver(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *Options) {
		o.Bin, o.HostEnv, o.IdleTimeout = os.Args[0], []string{"AGENTD_FAKE=opencode"}, time.Hour
	})
	svc := filepath.Join(e.state, "service.json")
	registration, _ := os.ReadFile(svc)
	os.Remove(svc)
	id := newSession(t, e, "run")
	pr := waitRequest[event.PermissionRequest](t, e, id)
	if e.a.ownPID() <= 0 {
		t.Fatal("no own server")
	}
	// The shared service comes up; it sees the same session (one database).
	now := time.Now().UnixMilli()
	e.fake.AddSession(map[string]any{"id": id, "title": "", "location": map[string]any{"directory": t.TempDir()},
		"time": map[string]any{"created": now, "updated": now}}, nil, nil)
	os.WriteFile(svc, registration, 0o600)
	if s, _, _ := e.a.Lookup(ctx, id); s.Liveness != provider.Unknown {
		t.Fatalf("both servers up: %+v", s)
	}
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: id}); !errors.As(err, &conflict) {
		t.Fatalf("prompt without force: %v", err)
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{}); len(got) != 1 || got[0].ID != id || got[0].Liveness != provider.Unknown {
		t.Fatalf("listed %+v", got)
	}
	// Its turn ends: the own server ends long before its idle timeout, and the session is the shared one's.
	if err := e.a.Permission(ctx, id, pr.ToolUseID, approval.Allow); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); e.a.ownPID() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("own server still running after the hand-over")
		}
	}
	if s, _, _ := e.a.Lookup(ctx, id); s.Liveness != provider.Hosted {
		t.Fatalf("after the hand-over: %+v", s)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	lastRequest(t, e.fake, "POST", "/api/session/"+id+"/prompt")
}
