package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/provider"
	"github.com/prototux/agentd/internal/testutil/fakecodex"
)

func TestMain(m *testing.M) {
	if os.Getenv("AGENTD_FAKE") == "codex" {
		fakecodex.Main()
	}
	os.Exit(m.Run())
}

// hostedAdapter runs this test binary as the fake app-server (internal/testutil/fakecodex).
func hostedAdapter(t *testing.T, configure ...func(*Options)) (*Adapter, *hub.Hub, string) {
	t.Helper()
	root := t.TempDir()
	var a *Adapter
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if _, ok, _ := a.Lookup(ctx, id); !ok {
			return nil, false, nil
		}
		f, err := a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, Retry: time.Millisecond})
	opts := Options{Home: filepath.Join(root, "codex-home"), Bin: os.Args[0], HostEnv: []string{"AGENTD_FAKE=codex"},
		Sink: h, Broker: approval.NewBroker(h), ProcTTL: time.Nanosecond, StartTimeout: 10 * time.Second, Version: "test"}
	for _, c := range configure {
		c(&opts)
	}
	a = New(opts)
	t.Cleanup(func() { a.Close(2 * time.Second); h.Close() })
	return a, h, root
}

func untilN(t *testing.T, h *hub.Hub, id string, ok func(event.Message) bool, n int) []event.Message {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var msgs []event.Message
		seen := 0
		for _, e := range h.After(id, 0) {
			msgs = append(msgs, e.Msg)
			if ok(e.Msg) {
				if seen++; seen == n {
					return msgs
				}
			}
		}
	}
	var msgs []event.Message
	for _, e := range h.After(id, 0) {
		msgs = append(msgs, e.Msg)
	}
	t.Fatalf("message never came: %s", types(msgs))
	return nil
}

func isResult(m event.Message) bool { _, ok := m.(event.Result); return ok }

func is[T event.Message](m event.Message) bool { _, ok := m.(T); return ok }

func lastResult(msgs []event.Message) event.Result { return msgs[len(msgs)-1].(event.Result) }

func last[T event.Message](msgs []event.Message) T {
	for i := len(msgs) - 1; i >= 0; i-- {
		if m, ok := msgs[i].(T); ok {
			return m
		}
	}
	var zero T
	return zero
}

func TestHostedCodex(t *testing.T) {
	a, h, root := hostedAdapter(t)
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := untilN(t, h, id, isResult, 1)
	if got := types(msgs); got != "user_prompt status:busy status:text_start text_delta text_delta status:text_end result" {
		t.Fatalf("sequence %s", got)
	}
	if r := lastResult(msgs); !r.Success || r.Text != "echo: say hi" || *r.InputTokens != 10 || *r.OutputTokens != 5 || r.Provider != Name {
		t.Fatalf("%+v", r)
	}
	s, ok, _ := a.Lookup(ctx, id)
	if !ok || s.Liveness != provider.Hosted || s.Drive.Prompt != provider.DriveHosted || !s.Drive.CanApprove || !s.Experimental {
		t.Fatalf("%+v", s)
	}
	// The child holds the writer lock; agentd tells it is its own.
	if o := a.liveness()[id]; o.liveness != provider.Hosted {
		t.Fatalf("lock owner %+v", o)
	}

	// Started as "codex app-server", sandboxed and asking whatever config.toml says.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "args", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 2)); r.Text != hostedArgs {
		t.Fatalf("%+v", r)
	}

	// A command approval goes to the phone; allowAlways is acceptForSession.
	for i, c := range []struct{ answer, want string }{{"allow", "accept"}, {"allowAlways", "acceptForSession"}, {"deny", "decline"}} {
		if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "run it", SessionID: id}); err != nil {
			t.Fatal(err)
		}
		msgs := untilN(t, h, id, is[event.PermissionRequest], i+1)
		pr := last[event.PermissionRequest](msgs)
		if pr.ToolName != "shell" || pr.Detail != "rm -rf build" || pr.Description != "needs to delete build" || pr.ToolUseID != "call_run" || len(pr.Options) != 3 {
			t.Fatalf("%+v", pr)
		}
		if st, _, _ := a.Lookup(ctx, id); st.Status != event.SessionAwaiting {
			t.Fatalf("status %s", st.Status)
		}
		// Named by its toolUseId: the broker refuses an id-less answer for 2 s after the previous one.
		if err := a.Permission(ctx, id, pr.ToolUseID, c.answer); err != nil {
			t.Fatal(err)
		}
		msgs = untilN(t, h, id, isResult, 3+i)
		if r := lastResult(msgs); r.Text != "decision: "+c.want {
			t.Fatalf("%s: %+v", c.answer, r)
		}
		if end := last[event.ToolEnd](msgs); end.ToolID != "call_run" || end.Summary != "rm -rf build" {
			t.Fatalf("%+v", end)
		}
	}

	// A file change approval shows the path from item/started.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "edit notes", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if pr := last[event.PermissionRequest](untilN(t, h, id, is[event.PermissionRequest], 4)); pr.ToolName != "apply_patch" || pr.Detail != "notes.txt" {
		t.Fatalf("%+v", pr)
	}
	if err := a.Permission(ctx, id, "call_edit", "allow"); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 6)); r.Text != "decision: accept" {
		t.Fatalf("%+v", r)
	}

	// A question: answered by text, sent back under Codex's question id.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "ask me", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	q := last[event.UserQuestion](untilN(t, h, id, is[event.UserQuestion], 1))
	if len(q.Questions) != 1 || q.Questions[0].Question != "Tea or coffee?" || q.Questions[0].Header != "Beverage" || len(q.Questions[0].Options) != 2 {
		t.Fatalf("%+v", q)
	}
	if err := a.Question(ctx, id, "", map[string]string{"": "Coffee"}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 7)); r.Text != "answer: Coffee" {
		t.Fatalf("%+v", r)
	}

	// The plan is task progress.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "plan", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if p := last[event.TaskProgress](untilN(t, h, id, isResult, 8)); p.Total != 3 || p.Completed != 1 || p.Current != "write" {
		t.Fatalf("%+v", p)
	}

	// Interrupt: turn/interrupt with the running turn's id; the queue is dropped.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "sleep", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	untilN(t, h, id, is[event.ToolStart], 5) // call_run x3, call_edit, then call_sleep
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "after", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if n := last[event.Notification](untilN(t, h, id, is[event.Notification], 1)); n.Title != "Queued" {
		t.Fatalf("%+v", n)
	}
	if err := a.Interrupt(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 9)); r.Success || r.Text != "Interrupted by user" {
		t.Fatalf("%+v", r)
	}
	var bad provider.RequestError
	if err := a.Interrupt(ctx, id); !errors.As(err, &bad) {
		t.Fatalf("interrupt while idle: %v", err)
	}

	// A failed turn: a retry notice, then the error and an unsuccessful result.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "fail", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 10)
	if r := lastResult(msgs); r.Success || r.Text != "model unavailable" {
		t.Fatalf("%+v", r)
	}
	if e := last[event.Error](msgs); e.Message != "model unavailable" {
		t.Fatalf("%+v", e)
	}
	if n := last[event.Notification](msgs); !strings.HasPrefix(n.Message, "Retrying") {
		t.Fatalf("%+v", n)
	}

	// A server request agentd does not know is refused, not left hanging.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "oddreq", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 11)); r.Text != "refused: agentd does not handle item/unknown/requestSomething" {
		t.Fatalf("%+v", r)
	}

	// The rollout the fake wrote follows the documented format: Discover lists it.
	if s, ok, _ := a.Lookup(ctx, id); !ok || s.Path == "" || s.Cwd != root {
		t.Fatalf("%+v", s)
	}
}

func TestHostedCodexApprovalTimeout(t *testing.T) {
	a, h, root := hostedAdapter(t, func(o *Options) { o.ApprovalTimeout = 50 * time.Millisecond })
	id, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "run", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := untilN(t, h, id, isResult, 1)
	if r := lastResult(msgs); r.Text != "decision: decline" {
		t.Fatalf("%+v", r)
	}
	if pr := last[event.PermissionResult](msgs); pr.Decision != approval.Expired {
		t.Fatalf("%+v", pr)
	}
}

func TestHostedCodexResumeAndFork(t *testing.T) {
	a, h, root := hostedAdapter(t, func(o *Options) { o.IdleTimeout = 100 * time.Millisecond })
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "first", Cwd: root, Model: "gpt-fake"})
	if err != nil {
		t.Fatal(err)
	}
	untilN(t, h, id, isResult, 1)
	// Idle: stdin closed, the app-server ends and drops its writer lock.
	for deadline := time.Now().Add(10 * time.Second); a.IsHosted(id); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still hosted after the idle timeout")
		}
	}
	if s, _, _ := a.Lookup(ctx, id); s.Liveness != provider.Ended {
		t.Fatalf("%+v", s)
	}
	// Resumed under its id.
	if got, err := a.Prompt(ctx, provider.PromptRequest{Text: "second", SessionID: id}); err != nil || got != id {
		t.Fatalf("%s %v", got, err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 2)); r.Text != "echo: second" {
		t.Fatalf("%+v", r)
	}
	hist, _ := a.History(ctx, id, 10)
	if len(hist) != 4 || hist[2].Text != "second" {
		t.Fatalf("history %+v", hist)
	}
	// A fork is a new thread with the history; the original is left alone.
	fork, err := a.Prompt(ctx, provider.PromptRequest{Text: "third", SessionID: id, Fork: true})
	if err != nil || fork == id || !provider.ValidID(fork) {
		t.Fatalf("fork %q %v", fork, err)
	}
	if r := lastResult(untilN(t, h, fork, isResult, 1)); r.Text != "echo: third" {
		t.Fatalf("%+v", r)
	}
	if fh, _ := a.History(ctx, fork, 10); len(fh) != 6 || fh[0].Text != "first" {
		t.Fatalf("fork history %+v", fh)
	}
	// The fork is opened sandboxed and asking the phone as well: without the overrides in thread/fork it
	// would keep whatever sandbox the parent or config.toml had (danger-full-access never asks).
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "args", SessionID: fork}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, fork, isResult, 2)); r.Text != hostedArgs {
		t.Fatalf("fork %+v", r)
	}
}

// hostedArgs is the fake's "args" answer for a thread agentd opened: sandboxed and asking the user, on the
// thread and on every turn, whatever config.toml says.
const hostedArgs = "args: app-server policy=on-request sandbox=workspace-write reviewer=user turnSandbox=workspaceWrite"

func TestHostedCodexWriterConflict(t *testing.T) {
	home := codexHome(t)
	// The lock table says nobody writes the thread, but a writer holds it: Codex refuses, agentd says 409.
	empty := filepath.Join(t.TempDir(), "locks")
	os.WriteFile(empty, nil, 0o644)
	a, _, _ := hostedAdapter(t, func(o *Options) { o.Home, o.Locks = home, empty })
	holdLock(t, home, legacyID)
	// Point the thread at a directory that exists, so the resume reaches Codex.
	path := a.metaPath(t, legacyID)
	b, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "/work/proj", t.TempDir())), 0o644)
	_, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "x", SessionID: legacyID})
	if !errors.Is(err, provider.ErrSessionLive) || a.IsHosted(legacyID) {
		t.Fatalf("%v", err)
	}
}

func TestHostedCodexNotInstalled(t *testing.T) {
	a, _, root := hostedAdapter(t, func(o *Options) { o.Bin = filepath.Join(t.TempDir(), "codex") })
	_, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "x", Cwd: root})
	if !errors.Is(err, provider.ErrNotImplemented) || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("%v", err)
	}
}
