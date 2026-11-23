package hermes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
	"github.com/prototux/agentd/internal/testutil/fakehermes"
)

func strict(f *fakehermes.Server, _ *Options) { f.RequireSubscription = true }

func newSession(t *testing.T, e *env, text string) string {
	t.Helper()
	id, err := e.a.Prompt(context.Background(), provider.PromptRequest{Text: text, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !provider.ValidID(id) {
		t.Fatalf("id %q", id)
	}
	return id
}

func calls(f *fakehermes.Server, method, id string) []fakehermes.Call {
	var out []fakehermes.Call
	for _, c := range f.Calls() {
		if c.Method == method && (id == "" || c.Params["session_id"] == id) {
			out = append(out, c)
		}
	}
	return out
}

func resultText(text string) func(event.Message) bool {
	return func(m event.Message) bool { r, ok := m.(event.Result); return ok && r.Text == text }
}

func TestPromptNewSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, strict)
	id := newSession(t, e, "hello")
	until(t, e.h, id, resultText("echo: hello"), 1)
	c := calls(e.fake, "session.create", "")
	if len(c) != 1 || c[0].Params["source"] != "cli" || !strings.HasPrefix(c[0].Params["request_id"].(string), "agentd-") {
		t.Fatalf("create %+v", c)
	}
	if cl, _ := c[0].Params["client"].(map[string]any); cl["name"] != "agentd" {
		t.Fatalf("client attribution: %+v", c[0].Params)
	}
	if r := calls(e.fake, "session.resume", id); len(r) != 1 || r[0].Params["omit_messages"] != true {
		t.Fatalf("resume %+v", r)
	}
	s, ok, err := e.a.Lookup(ctx, id)
	if !ok || err != nil || s.Liveness != provider.Hosted || s.Drive.Prompt != provider.DriveHosted || !s.Drive.CanApprove ||
		!s.Drive.CanAnswer || !s.Drive.CanAbort || !s.Experimental {
		t.Fatalf("hosted session %+v %v %v", s, ok, err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "again", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs := until(t, e.h, id, resultText("echo: again"), 1)
	if got := types(msgs); !strings.HasPrefix(got, "user_prompt status:busy text_delta result status:idle user_prompt status:busy text_delta result") {
		t.Fatalf("messages %s", got)
	}
	if r := last[event.Result](t, msgs); r.InputTokens == nil || *r.InputTokens != 12 || !r.Success {
		t.Fatalf("usage from message.complete: %+v", r)
	}
	if n := len(calls(e.fake, "session.resume", id)); n != 1 {
		t.Fatalf("attached %d times", n)
	}
	var bad provider.RequestError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: id, Model: "m"}); !errors.As(err, &bad) {
		t.Fatalf("model on a session: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: id, Fork: true}); !errors.Is(err, provider.ErrNotImplemented) {
		t.Fatalf("fork: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", Cwd: "relative"}); !errors.As(err, &bad) {
		t.Fatalf("relative cwd: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: "20200101_000000_ffffff"}); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}

// TestResumeStored: an ended session is adopted by session.resume, then prompted.
func TestResumeStored(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, strict)
	e.addFixtures(t)
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "continue", SessionID: fixtureID}); err != nil {
		t.Fatal(err)
	}
	until(t, e.h, fixtureID, resultText("echo: continue"), 1)
	if s, _, _ := e.a.Lookup(ctx, fixtureID); s.Liveness != provider.Hosted {
		t.Fatalf("after resume: %+v", s)
	}
}

func TestPermission(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, strict)
	for _, c := range []struct{ decision, want string }{
		{approval.Allow, "decision: once"}, {approval.AllowAlways, "decision: session"}, {approval.Deny, "decision: deny"},
	} {
		id := newSession(t, e, "run it")
		msgs := until(t, e.h, id, is[event.PermissionRequest], 1)
		req := last[event.PermissionRequest](t, msgs)
		keys := []string{}
		for _, o := range req.Options {
			keys = append(keys, o.Key)
		}
		if req.ToolName != "terminal" || !strings.Contains(req.Detail, "rm -rf build") || !slices.Contains(keys, approval.AllowAlways) {
			t.Fatalf("request %+v", req)
		}
		if err := e.a.Permission(ctx, id, req.ToolUseID, c.decision); err != nil {
			t.Fatal(err)
		}
		until(t, e.h, id, resultText(c.want), 1)
		r := calls(e.fake, "approval.respond", id)
		if len(r) != 1 || r[0].Params["prompt_id"] != req.ToolUseID || r[0].Params["execution_generation"] != float64(1) {
			t.Fatalf("respond %+v", r)
		}
	}
}

func TestEditApprovalOffersNoAlways(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	id := newSession(t, e, "edit it")
	req := last[event.PermissionRequest](t, until(t, e.h, id, is[event.PermissionRequest], 1))
	if req.ToolName != "edit" || len(req.Options) != 2 {
		t.Fatalf("edit request %+v", req)
	}
	if err := e.a.Permission(ctx, id, "", approval.Allow); err != nil {
		t.Fatal(err)
	}
	until(t, e.h, id, resultText("decision: once"), 1)
}

func TestApprovalTimeout(t *testing.T) {
	e := newEnv(t, func(_ *fakehermes.Server, o *Options) { o.ApprovalTimeout = 50 * time.Millisecond })
	id := newSession(t, e, "run it")
	msgs := until(t, e.h, id, resultText("decision: deny"), 1)
	if r := last[event.PermissionResult](t, msgs); r.Decision != approval.Expired {
		t.Fatalf("closing result %+v", r)
	}
}

// TestAnsweredInTerminal: the terminal's panel answers first; approval.settled closes the phone's card.
func TestAnsweredInTerminal(t *testing.T) {
	e := newEnv(t)
	id := newSession(t, e, "run it")
	until(t, e.h, id, is[event.PermissionRequest], 1)
	var pid string
	waitFor(t, "the prompt", func() bool { p := e.fake.Pending(id); pid = strings.Join(p, ""); return len(p) == 1 })
	if !e.fake.Answer(id, pid, "always") {
		t.Fatal("not answered")
	}
	msgs := until(t, e.h, id, resultText("decision: always"), 1)
	waitFor(t, "the card to close", func() bool { return !e.a.opts.Broker.Pending(id) })
	if r := last[event.PermissionResult](t, all(e.h, id)); r.Decision != approval.Expired {
		t.Fatalf("card not closed: %s", types(msgs))
	}
	if n := len(calls(e.fake, "approval.respond", id)); n != 0 {
		t.Fatalf("agentd answered too (%d)", n)
	}
}

func TestClarify(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, strict)
	id := newSession(t, e, "ask me")
	q := last[event.UserQuestion](t, until(t, e.h, id, is[event.UserQuestion], 1))
	if len(q.Questions) != 1 || q.Questions[0].Question != "Which database?" || len(q.Questions[0].Options) != 2 || q.Questions[0].MultiSelect {
		t.Fatalf("question %+v", q)
	}
	if err := e.a.Question(ctx, id, q.ToolUseID, map[string]string{"Which database?": "SQLite"}); err != nil {
		t.Fatal(err)
	}
	until(t, e.h, id, resultText("answer: SQLite"), 1)

	id = newSession(t, e, "pick some")
	q = last[event.UserQuestion](t, until(t, e.h, id, is[event.UserQuestion], 1))
	if !q.Questions[0].MultiSelect {
		t.Fatalf("multi-select %+v", q)
	}
	if err := e.a.Question(ctx, id, "", map[string]string{"0": "Postgres (Recommended), SQLite"}); err != nil {
		t.Fatal(err)
	}
	until(t, e.h, id, resultText(`answer: ["Postgres (Recommended)","SQLite"]`), 1)
}

func TestInterruptAndFailure(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, strict)
	id := newSession(t, e, "sleep")
	waitFor(t, "the turn", func() bool { s, _, _ := e.a.Lookup(ctx, id); return s.Status == event.SessionBusy })
	if err := e.a.Interrupt(ctx, id); err != nil {
		t.Fatal(err)
	}
	msgs := until(t, e.h, id, resultText("Interrupted by user"), 1)
	if r := last[event.Result](t, msgs); r.Success {
		t.Fatalf("interrupted result %+v", r)
	}
	if c := calls(e.fake, "session.interrupt", id); len(c) != 1 || c[0].Params["execution_generation"] != float64(1) {
		t.Fatalf("interrupt %+v", c)
	}
	var bad provider.RequestError
	waitFor(t, "idle", func() bool { s, _, _ := e.a.Lookup(ctx, id); return s.Status == event.SessionIdle })
	if err := e.a.Interrupt(ctx, id); !errors.As(err, &bad) {
		t.Fatalf("interrupt when idle: %v", err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "fail now", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs = until(t, e.h, id, resultText("model call failed"), 1)
	if r := last[event.Result](t, msgs); r.Success || last[event.Error](t, msgs).Message != "model call failed" {
		t.Fatalf("failed turn %s", types(msgs))
	}
}

// TestTerminalSession (S8): a session another client holds is never resumed, prompted or forked through
// the gateway, force or not.
func TestTerminalSession(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	e.fake.SetExternal(untitledID, true, false)
	s, _, _ := e.a.Lookup(ctx, untitledID)
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveNone || s.Drive.CanApprove {
		t.Fatalf("terminal session %+v", s)
	}
	for _, req := range []provider.PromptRequest{{Force: true}, {Fork: true}} {
		req.Text, req.SessionID = "x", untitledID
		if _, err := e.a.Prompt(ctx, req); !errors.Is(err, provider.ErrSessionLive) {
			t.Fatalf("%+v: %v", req, err)
		}
	}
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: untitledID}); !errors.As(err, &conflict) {
		t.Fatalf("no pane: %v", err)
	}
	if err := e.a.Interrupt(ctx, untitledID); err == nil {
		t.Fatal("interrupted an idle terminal session")
	}
	for _, m := range []string{"session.resume", "prompt.submit", "session.interrupt"} {
		if c := calls(e.fake, m, untitledID); len(c) != 0 {
			t.Fatalf("%s sent for a terminal session: %+v", m, c)
		}
	}
}

// addProc puts a process into the fake /proc: argv, cwd, and its terminal (tty 34817, foreground) for
// the tmux pane check.
func addProc(t *testing.T, root string, pid int, cwd string, args ...string) {
	t.Helper()
	p := strconv.Itoa(pid)
	dir := filepath.Join(root, p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
	os.WriteFile(filepath.Join(dir, "stat"), []byte(p+" (hermes) S 1 "+p+" "+p+" 34817 "+p+" 0\n"), 0o644)
	if cwd != "" {
		os.Symlink(cwd, filepath.Join(dir, "cwd"))
	}
}

func TestInteractive(t *testing.T) {
	for _, c := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"hermes"}, true},
		{[]string{"/usr/bin/python3", "/home/u/.local/bin/hermes", "--resume", fixtureID}, true},
		{[]string{"hermes", "chat"}, true},
		{[]string{"hermes", "--tui"}, true},
		{[]string{"hermes", "chat", "-q", "hi"}, false},
		{[]string{"hermes", "gateway", "run"}, false},
		{[]string{"hermes", "acp"}, false},
		{[]string{"hermes-agent"}, false},
	} {
		rest, ok := hermesArgs(c.args)
		if got := ok && interactive(rest); got != c.ok {
			t.Errorf("%v: %v", c.args, got)
		}
	}
}

func TestTmuxDriving(t *testing.T) {
	ctx := context.Background()
	pid := os.Getpid()
	var mu sync.Mutex
	var keys []string
	sent := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(keys) }
	e := newEnv(t, func(_ *fakehermes.Server, o *Options) {
		o.Tmux = &inject.Tmux{Proc: procscan.Scanner{Root: o.Proc.Root}, TTYDev: func(string) (uint64, bool) { return 34817, true },
			Run: func(_ []byte, args ...string) ([]byte, error) {
				if args[0] == "list-panes" {
					return []byte("%7\t" + strconv.Itoa(pid) + "\tdev\t0\t/dev/pts/1\n"), nil
				}
				mu.Lock()
				keys = append(keys, strings.Join(args, " "))
				mu.Unlock()
				return nil, nil
			}}
	})
	e.addFixtures(t)
	e.fake.SetExternal(untitledID, true, false)
	addProc(t, e.proc, pid, "/work/hermes/lib", "hermes") // bare: matched by its directory
	s, _, _ := e.a.Lookup(ctx, untitledID)
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveTmux || !s.Drive.CanAbort || s.PID != pid {
		t.Fatalf("%+v", s)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: untitledID}); err != nil {
		t.Fatal(err)
	}
	if k := sent(); len(k) != 2 || k[0] != "send-keys -t %7 -l -- hello" || k[1] != "send-keys -t %7 Enter" {
		t.Fatalf("keys %v", k)
	}
	var bad provider.RequestError
	if err := e.a.Interrupt(ctx, untitledID); !errors.As(err, &bad) {
		t.Fatalf("Ctrl+C on an idle CLI (a second one would exit it): %v", err)
	}
	e.fake.SetExternal(untitledID, true, true)
	var conflict provider.ConflictError
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "y", SessionID: untitledID}); !errors.As(err, &conflict) {
		t.Fatalf("typed during a turn: %v", err)
	}
	if err := e.a.Interrupt(ctx, untitledID); err != nil {
		t.Fatal(err)
	}
	if k := sent(); len(k) != 3 || k[2] != "send-keys -t %7 C-c" {
		t.Fatalf("keys %v", k)
	}
	// A second Stop right after (a double tap, a retry) is refused: two Ctrl+C within 2 s exit the CLI.
	if err := e.a.Interrupt(ctx, untitledID); !errors.As(err, &conflict) || len(sent()) != 3 {
		t.Fatalf("second interrupt: %v, keys %v", err, sent())
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "z", SessionID: untitledID, Drive: provider.DriveHosted}); !errors.As(err, &conflict) {
		t.Fatalf("hosted drive of a terminal session: %v", err)
	}
	// The Ink TUI names its session but its keys are not documented: watched, not typed into.
	os.RemoveAll(filepath.Join(e.proc, strconv.Itoa(pid)))
	addProc(t, e.proc, pid, "/elsewhere", "hermes", "--tui", "--resume", untitledID)
	e.a.mu.Lock()
	e.a.procs = procCache{}
	e.a.mu.Unlock()
	if s, _, _ := e.a.Lookup(ctx, untitledID); s.PID != pid || s.Drive.Prompt != provider.DriveNone {
		t.Fatalf("tui: %+v", s)
	}
}

// TestReconnect: the connection drops with an approval open; its card closes, and the next connection
// attaches again and asks it again from the snapshot.
func TestReconnect(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(f *fakehermes.Server, _ *Options) {
		f.RequireSubscription, f.Duplicate, f.Fragment = true, true, true
	})
	id := newSession(t, e, "run it")
	until(t, e.h, id, is[event.PermissionRequest], 1)
	e.fake.DropConnections()
	msgs := until(t, e.h, id, is[event.PermissionRequest], 2) // the follower's next poll reconnects
	if n := len(calls(e.fake, "session.resume", id)); n != 2 {
		t.Fatalf("attached %d times", n)
	}
	// Named: an answer without an id is refused right after a card closed unanswered (broker rule).
	if err := e.a.Permission(ctx, id, last[event.PermissionRequest](t, msgs).ToolUseID, approval.Allow); err != nil {
		t.Fatal(err)
	}
	until(t, e.h, id, resultText("decision: once"), 1)
	if n := strings.Count(types(all(e.h, id)), "permission_request"); n != 2 {
		t.Fatalf("%d requests (a replayed frame asked twice?)", n)
	}
}

func TestStartGateway(t *testing.T) {
	ctx := context.Background()
	var home string
	cfg := func(start bool) func(*fakehermes.Server, *Options) {
		return func(f *fakehermes.Server, o *Options) {
			f.Hidden, f.RequireSubscription = true, true
			o.Bin, o.StartGateway, home = os.Args[0], start, f.Home
		}
	}
	e := newEnv(t, cfg(false))
	e.a.opts.HostEnv = []string{"AGENTD_FAKE=hermes", "AGENTD_FAKE_HERMES_CONTROL=" + e.fake.ControlPath, "AGENTD_FAKE_HERMES_HOME=" + home}
	if got, err := e.a.Discover(ctx, provider.ListOptions{}); err != nil || len(got) != 0 {
		t.Fatalf("discover without gateway: %v %v", got, err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hi", Cwd: t.TempDir()}); !errors.Is(err, errNoGateway) {
		t.Fatalf("prompt without --hermes-start-gateway: %v", err)
	}
	if v := e.fake.Verbs(); len(v) != 0 {
		t.Fatalf("the CLI ran without a socket: %v", v)
	}

	e = newEnv(t, cfg(true))
	e.a.opts.HostEnv = []string{"AGENTD_FAKE=hermes", "AGENTD_FAKE_HERMES_CONTROL=" + e.fake.ControlPath, "AGENTD_FAKE_HERMES_HOME=" + home}
	id := newSession(t, e, "hello")
	until(t, e.h, id, resultText("echo: hello"), 1)
	if v := e.fake.Verbs(); !slices.Contains(v, "fake-start") {
		t.Fatalf("gateway not started through the CLI: %v", v)
	}
	// Started, it is published: the next connection takes the control socket.
	if _, err := os.Stat(filepath.Join(home, "gateway.sock.path")); err != nil {
		t.Fatal(err)
	}
}

func TestIdleDetachAndClose(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(_ *fakehermes.Server, o *Options) { o.IdleTimeout = 50 * time.Millisecond })
	id := newSession(t, e, "hello")
	until(t, e.h, id, resultText("echo: hello"), 1)
	waitFor(t, "the idle detach", func() bool { return e.fake.Subscribed(id) == 0 })
	if s, _, _ := e.a.Lookup(ctx, id); s.Liveness != provider.Ended {
		t.Fatalf("after detach %+v", s)
	}
	if c := calls(e.fake, "session.detach", id); len(c) != 1 || c[0].Params["subscription_id"] == "" {
		t.Fatalf("detach %+v", c)
	}

	e2 := newEnv(t)
	id = newSession(t, e2, "hello")
	until(t, e2.h, id, resultText("echo: hello"), 1)
	e2.a.Close(time.Second)
	if n := e2.fake.Subscribed(id); n != 0 {
		t.Fatalf("still attached after Close (%d)", n)
	}
	if _, err := e2.a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: id}); err == nil {
		t.Fatal("prompt after Close")
	}
}
