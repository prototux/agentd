package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
	"github.com/prototux/agentd/internal/testutil/fakeclaude"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeclaude.Env) == "claude" {
		fakeclaude.Main()
	}
	os.Exit(m.Run())
}

type hooked map[string]bool

func (h hooked) Hooked(id string) bool     { return h[id] }
func (h hooked) DialogOpen(id string) bool { return h[id+"/dialog"] }

// hostedAdapter is an adapter whose "claude" is this test binary running the fake, wired to a real hub.
func hostedAdapter(t *testing.T, opts Options) (*Adapter, *hub.Hub, string) {
	t.Helper()
	root := t.TempDir()
	claudeHome := filepath.Join(root, ".claude")
	os.MkdirAll(filepath.Join(claudeHome, "sessions"), 0o700)
	var a *Adapter
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if _, ok, _ := a.Lookup(ctx, id); !ok {
			return nil, false, nil
		}
		f, err := a.Follow(ctx, id)
		return f, true, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, Retry: time.Millisecond})
	opts.Home = claudeHome
	opts.Bin = os.Args[0]
	opts.HostEnv = []string{fakeclaude.Env + "=claude", "FAKE_CLAUDE_HOME=" + claudeHome}
	opts.Sink = h
	if opts.Broker == nil {
		opts.Broker = approval.NewBroker(h)
	}
	opts.RegistryTTL = time.Nanosecond
	a = New(opts)
	t.Cleanup(func() { a.Close(2 * time.Second); h.Close() })
	return a, h, root
}

// until waits for a message matching ok in the session's buffer and returns the buffer up to it.
func until(t *testing.T, h *hub.Hub, id string, ok func(event.Message) bool) []event.Message {
	t.Helper()
	return untilN(t, h, id, ok, 1)
}

// untilN waits for the n-th matching message.
func untilN(t *testing.T, h *hub.Hub, id string, ok func(event.Message) bool, n int) []event.Message {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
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
		time.Sleep(5 * time.Millisecond)
	}
	var got []string
	for _, e := range h.After(id, 0) {
		got = append(got, e.Msg.Type())
	}
	t.Fatalf("message never came; buffer: %v", got)
	return nil
}

func isResult(m event.Message) bool { _, ok := m.(event.Result); return ok }

func is[T event.Message](m event.Message) bool { _, ok := m.(T); return ok }

func TestHostedNewSessionStreamsATurn(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{})
	ctx := context.Background()
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", Cwd: "relative"}); err == nil {
		t.Fatal("relative cwd accepted")
	}
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root, Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	msgs := until(t, h, id, isResult)
	if got := types(msgs); got != "user_prompt status:busy status:think_start status:think_end status:text_start text_delta text_delta status:text_end result" {
		t.Fatalf("sequence %s", got)
	}
	text := msgs[5].(event.TextDelta).Text + msgs[6].(event.TextDelta).Text
	res := msgs[8].(event.Result)
	if text != "echo: say hi" || !res.Success || res.Text != "echo: say hi" || *res.Turns != 1 || *res.CostUsd != 0.01 ||
		*res.InputTokens != 110 || *res.OutputTokens != 5 || res.SessionID != id {
		t.Fatalf("text %q result %+v", text, res)
	}
	until(t, h, id, func(m event.Message) bool { st, ok := m.(event.Status); return ok && st.State == event.StateIdle })

	s, ok, _ := a.Lookup(ctx, id)
	if !ok || s.Liveness != provider.Hosted || s.Drive.Prompt != provider.DriveHosted || !s.Drive.CanApprove || s.Status != event.SessionIdle || s.Cwd != root {
		t.Fatalf("lookup %+v %v", s, ok)
	}
	list, _ := a.Discover(ctx, provider.ListOptions{})
	if len(list) != 1 || list[0].ID != id || list[0].Liveness != provider.Hosted {
		t.Fatalf("discover %+v", list)
	}

	// Watching the session must not replay the transcript the process wrote.
	sub, backlog := h.Subscribe(ctx, id)
	defer sub.Close()
	time.Sleep(50 * time.Millisecond)
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "again", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 2)
	prompts := 0
	for _, m := range msgs {
		if is[event.UserPrompt](m) {
			prompts++
		}
	}
	if prompts != 2 || len(backlog) == 0 {
		t.Fatalf("prompts %d (want 2), backlog %d: %s", prompts, len(backlog), types(msgs))
	}
	if r := msgs[len(msgs)-1].(event.Result); *r.CostUsd != 0.01 || r.Text != "echo: again" {
		t.Fatalf("second result %+v (cost is per turn)", r)
	}
}

func TestHostedPermissionQuestionInterrupt(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "run bash", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := until(t, h, id, is[event.PermissionRequest])
	pr := msgs[len(msgs)-1].(event.PermissionRequest)
	if pr.ToolName != "Bash" || pr.Detail != "touch b.txt" || pr.Description != "Create file b.txt" || len(pr.Options) != 3 {
		t.Fatalf("%+v", pr)
	}
	if s, _, _ := a.Lookup(ctx, id); s.Status != event.SessionAwaiting {
		t.Fatalf("status %q while a permission is pending", s.Status)
	}
	// Queued behind the running turn.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "ask me", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if err := a.Permission(ctx, id, "", "deny"); err != nil {
		t.Fatal(err)
	}
	msgs = until(t, h, id, isResult)
	if r := msgs[len(msgs)-1].(event.Result); r.Text != "denied" {
		t.Fatalf("%+v", r)
	}
	msgs = until(t, h, id, is[event.UserQuestion])
	q := msgs[len(msgs)-1].(event.UserQuestion)
	if len(q.Questions) != 1 || q.Questions[0].Question != "Tea or coffee?" || q.ToolUseID == "" {
		t.Fatalf("%+v", q)
	}
	if err := a.Question(ctx, id, "", map[string]string{"Beverage": "Coffee"}); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 2)
	if r := msgs[len(msgs)-1].(event.Result); r.Text != "answer: Coffee" {
		t.Fatalf("%+v", r)
	}
	if err := a.Permission(ctx, id, "", "allow"); err == nil {
		t.Fatal("answer accepted with nothing pending")
	}

	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "sleep", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, func(m event.Message) bool {
		ts, ok := m.(event.ToolStart)
		return ok && ts.Name == "Bash" && len(h.After(id, 0)) > 0
	})
	time.Sleep(20 * time.Millisecond)
	if err := a.Interrupt(ctx, id); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 3)
	if r := msgs[len(msgs)-1].(event.Result); r.Success || r.Text != "Interrupted by user" {
		t.Fatalf("%+v", r)
	}
}

// S8: a hosted request the phone leaves unanswered is denied after ApprovalTimeout, and its card is
// closed with decision "expired".
func TestHostedApprovalTimeout(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{ApprovalTimeout: 100 * time.Millisecond})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "run bash", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := until(t, h, id, isResult)
	if r := msgs[len(msgs)-1].(event.Result); r.Text != "denied" {
		t.Fatalf("%+v", r)
	}
	var expired, noted, toldClaude bool
	for _, m := range msgs {
		switch m := m.(type) {
		case event.PermissionResult:
			expired = m.Decision == approval.Expired && m.ToolName == "Bash"
		case event.Notification:
			noted = noted || m.Message == approval.TimeoutMessage(100*time.Millisecond)
		case event.ToolEnd:
			toldClaude = toldClaude || strings.Contains(m.Detail.Output, "The phone did not answer within 100ms")
		}
	}
	if !expired || !noted || !toldClaude || a.opts.Broker.Pending(id) {
		t.Fatalf("expired %v noted %v told %v pending %v: %s", expired, noted, toldClaude, a.opts.Broker.Pending(id), types(msgs))
	}
	if err := a.Permission(ctx, id, "", "allow"); err == nil {
		t.Fatal("late answer accepted")
	}
}

func TestResumeAndFork(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "first", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	until(t, h, id, isResult)
	a.Close(2 * time.Second)
	for deadline := time.Now().Add(5 * time.Second); a.IsHosted(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hosted process did not end")
		}
	}
	s, ok, _ := a.Lookup(ctx, id)
	if !ok || s.Liveness != provider.Ended || s.Cwd != root {
		t.Fatalf("after exit %+v %v", s, ok)
	}

	// Resume: same id, the stale startup result is no turn, the cost is per turn.
	if got, err := a.Prompt(ctx, provider.PromptRequest{Text: "second", SessionID: id}); err != nil || got != id {
		t.Fatalf("%q %v", got, err)
	}
	msgs := untilN(t, h, id, isResult, 2)
	r := msgs[len(msgs)-1].(event.Result)
	if r.Text != "echo: second" || math.Abs(*r.CostUsd-0.01) > 1e-9 {
		t.Fatalf("resumed result %+v", r)
	}
	prompts := 0
	for _, m := range msgs {
		if is[event.UserPrompt](m) {
			prompts++
		}
	}
	if prompts != 2 {
		t.Fatalf("buffer %s", types(msgs))
	}

	fork, err := a.Prompt(ctx, provider.PromptRequest{Text: "third", SessionID: id, Fork: true})
	if err != nil || fork == id || fork == "" {
		t.Fatalf("fork %q %v", fork, err)
	}
	msgs = until(t, h, fork, isResult)
	if got := types(msgs); !strings.HasPrefix(got, "user_prompt status:busy") {
		t.Fatalf("fork buffer %s", got)
	}
	if st := msgs[1].(event.Status); st.SessionID != fork {
		t.Fatalf("fork status id %q", st.SessionID)
	}
	if !a.IsHosted(id) || !a.IsHosted(fork) {
		t.Fatal("original and fork should both be hosted")
	}
}

// hostedArgs is the process args of a's hosted session id, for asserting flags reached it.
func hostedArgs(t *testing.T, a *Adapter, id string) []string {
	t.Helper()
	h, ok := a.hostedSession(id)
	if !ok {
		t.Fatalf("session %s is not hosted", id)
	}
	return h.cmd.Args
}

// TestAppendSystemPromptAlwaysSet: a hosted Claude is told to use AskUserQuestion instead of asking in
// plain text (owner decision, 2026-11-25), for a new session, a resume and a fork alike.
func TestAppendSystemPromptAlwaysSet(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{})
	ctx := context.Background()
	hasPrompt := func(args []string) bool {
		for i, a := range args {
			if a == "--append-system-prompt" && i+1 < len(args) && args[i+1] == askUserQuestionPrompt {
				return true
			}
		}
		return false
	}

	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "first", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	until(t, h, id, isResult)
	if args := hostedArgs(t, a, id); !hasPrompt(args) {
		t.Fatalf("new session args %v", args)
	}
	a.Close(2 * time.Second)
	for deadline := time.Now().Add(5 * time.Second); a.IsHosted(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("hosted process did not end")
		}
	}

	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "second", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	untilN(t, h, id, isResult, 2)
	if args := hostedArgs(t, a, id); !hasPrompt(args) {
		t.Fatalf("resumed session args %v", args)
	}

	fork, err := a.Prompt(ctx, provider.PromptRequest{Text: "third", SessionID: id, Fork: true})
	if err != nil {
		t.Fatal(err)
	}
	until(t, h, fork, isResult)
	if args := hostedArgs(t, a, fork); !hasPrompt(args) {
		t.Fatalf("fork args %v", args)
	}
}

// liveRegistry registers this test process as a terminal Claude Code session.
func liveRegistry(t *testing.T, claudeHome, id, socket string) {
	t.Helper()
	pid := os.Getpid()
	start, _ := procscan.Default.StartTime(pid)
	entry := map[string]any{"pid": pid, "sessionId": id, "cwd": "/work", "procStart": start, "kind": "interactive",
		"status": "busy", "updatedAt": time.Now().UnixMilli(), "messagingSocketPath": socket}
	b, _ := json.Marshal(entry)
	dir := filepath.Join(claudeHome, "sessions")
	os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), b, 0o600)
	if socket != "" {
		os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".abc.key"), []byte(`{"peerToken":"tok","procStart":"`+start+`"}`), 0o600)
	}
}

func TestTerminalDelivery(t *testing.T) {
	ctx := context.Background()
	sock := filepath.Join(t.TempDir(), "in.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(c)
			var lines []string
			for sc.Scan() {
				lines = append(lines, sc.Text())
			}
			c.Close()
			got <- strings.Join(lines, "\n")
		}
	}()

	var calls []string
	// The registered process (this test) runs in the foreground of pane %7's terminal.
	proc := t.TempDir()
	pid := strconv.Itoa(os.Getpid())
	os.MkdirAll(filepath.Join(proc, pid), 0o755)
	os.WriteFile(filepath.Join(proc, pid, "stat"), []byte(pid+" (claude) S 1 "+pid+" "+pid+" 34817 "+pid+" 0\n"), 0o644)
	tm := &inject.Tmux{Proc: procscan.Scanner{Root: proc}, TTYDev: func(string) (uint64, bool) { return 34817, true },
		Run: func(_ []byte, args ...string) ([]byte, error) {
			if args[0] == "list-panes" {
				return []byte("%7\t" + pid + "\tagentd-claude-x\t0\t/dev/pts/1\n"), nil
			}
			calls = append(calls, strings.Join(args, " "))
			return nil, nil
		}}
	stop := &inject.StopQueue{}
	hk := hooked{"term": true}
	a, h, _ := hostedAdapter(t, Options{Tmux: tm, Stop: stop, Hooks: hk})
	liveRegistry(t, a.opts.Home, "term", sock)

	s, _, _ := a.Lookup(ctx, "term")
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveTmux || !s.Drive.CanApprove || !s.Drive.CanAbort {
		t.Fatalf("%+v", s)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: "term"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "send-keys -t %7 -l -- hello" || calls[1] != "send-keys -t %7 Enter" {
		t.Fatalf("tmux calls %v", calls)
	}
	if err := a.Interrupt(ctx, "term"); err != nil || calls[2] != "send-keys -t %7 Escape" {
		t.Fatalf("interrupt %v %v", err, calls)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "forced", SessionID: "term", Force: true}); err != provider.ErrSessionLive || a.IsHosted("term") || len(calls) != 3 {
		t.Fatalf("force with tmux: %v, hosted %v, calls %v", err, a.IsHosted("term"), calls)
	}

	// Never typed while a dialog may be open: the hooks saw one, or a PermissionRequest waits.
	hk["term/dialog"] = true
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "2 more things", SessionID: "term"}); err == nil {
		t.Fatal("typed while the hooks report an open dialog")
	}
	delete(hk, "term/dialog")
	askCtx, cancelAsk := context.WithCancel(ctx)
	go a.opts.Broker.Ask(askCtx, approval.Request{SessionID: "term", ToolName: "Bash"})
	for !a.opts.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "2 more things", SessionID: "term"}); err == nil {
		t.Fatal("typed while a permission request is pending")
	}
	cancelAsk()
	for a.opts.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	if len(calls) != 3 {
		t.Fatalf("keys sent while unsafe: %v", calls)
	}

	// Asked for by name: the inbox, then the Stop hook.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "via inbox", SessionID: "term", Drive: provider.DriveInbox}); err != nil {
		t.Fatal(err)
	}
	if msg := <-got; !strings.Contains(msg, `"token":"tok"`) || !strings.Contains(msg, `"content":"via inbox"`) {
		t.Fatalf("inbox got %s", msg)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "later", SessionID: "term", Drive: provider.DriveStopHook}); err != nil {
		t.Fatal(err)
	}
	if text, _ := stop.Pop("term"); text != "later" {
		t.Fatal("not queued for the Stop hook")
	}
	until(t, h, "term", is[event.Notification])
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: "term", Drive: "carrier-pigeon"}); err == nil {
		t.Fatal("unknown method accepted")
	}

	// Without tmux the inbox is the best method; without hooks or inbox nothing is left: 409.
	a.opts.Tmux = &inject.Tmux{Run: func([]byte, ...string) ([]byte, error) { return nil, os.ErrNotExist }}
	if s, _, _ := a.Lookup(ctx, "term"); s.Drive.Prompt != provider.DriveInbox || s.Drive.CanAbort {
		t.Fatalf("%+v", s.Drive)
	}
	if err := a.Interrupt(ctx, "term"); err == nil {
		t.Fatal("interrupt without tmux accepted")
	}
	liveRegistry(t, a.opts.Home, "term", "")
	delete(hk, "term")
	if s, _, _ := a.Lookup(ctx, "term"); s.Drive.Prompt != provider.DriveNone || s.Drive.CanApprove {
		t.Fatalf("%+v", s.Drive)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: "term"}); err != provider.ErrSessionLive {
		t.Fatalf("no method: %v", err)
	}
	// S8: force never hosts a session that runs in a terminal.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: "term", Force: true}); err != provider.ErrSessionLive || a.IsHosted("term") {
		t.Fatalf("force: %v, hosted %v", err, a.IsHosted("term"))
	}
}

// The idle timeout ends the process; when its exited channel closes the host is already gone, so a
// prompt waiting on it resumes the session instead of finding the dead host.
func TestIdleEndThenResume(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{IdleTimeout: 50 * time.Millisecond})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := a.hostedSession(id)
	until(t, h, id, isResult)
	select {
	case <-host.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("idle process never ended")
	}
	if a.IsHosted(id) {
		t.Fatal("exited closed while the host was still registered")
	}
	if err := host.prompt("late"); !errors.Is(err, errClosing) && err == nil {
		t.Fatalf("prompt to an ended host: %v", err)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi again", SessionID: id}); err != nil {
		t.Fatalf("resume after the idle end: %v", err)
	}
	untilN(t, h, id, isResult, 2)
}

// A session hosted with nobody following, then continued in a terminal: a follower created later
// skips only what the process published and shows the terminal's turn.
func TestFollowAfterHostedShowsLaterTerminalTurns(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{IdleTimeout: 50 * time.Millisecond})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := a.hostedSession(id)
	until(t, h, id, isResult)
	<-host.exited
	p, ok := a.path(id)
	if !ok {
		t.Fatal("no transcript")
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"user","uuid":"u-term","sessionId":"` + id + `","cwd":"` + root + `","message":{"role":"user","content":"typed in the terminal"}}` + "\n")
	f.Close()
	h.Touch(ctx, id)
	prompts := 0
	for _, e := range h.After(id, 0) {
		if up, ok := e.Msg.(event.UserPrompt); ok {
			prompts++
			if prompts == 2 && up.Text != "typed in the terminal" {
				t.Fatalf("second prompt %q", up.Text)
			}
		}
	}
	if prompts != 2 {
		t.Fatalf("%d prompts in the buffer, want the hosted one and the terminal one", prompts)
	}
}

// A session started on the phone and then resumed in a terminal ("agentd resume"): the terminal's
// process takes over, the hosted one ends, and prompts no longer go to it.
func TestTerminalResumeTakesOverHosted(t *testing.T) {
	a, h, root := hostedAdapter(t, Options{})
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	host, _ := a.hostedSession(id)
	until(t, h, id, isResult)

	liveRegistry(t, a.opts.Home, id, "") // this test process now has the session open in a terminal
	s, _, _ := a.Lookup(ctx, id)
	if s.Liveness != provider.Terminal || s.PID != os.Getpid() {
		t.Fatalf("after the terminal resumed it: %+v", s)
	}
	select {
	case <-host.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the hosted process did not end")
	}
	if a.IsHosted(id) {
		t.Fatal("still hosted")
	}
	// No tmux, relay or inbox here: the prompt is refused rather than resumed in a second process.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "again", SessionID: id}); !errors.Is(err, provider.ErrSessionLive) {
		t.Fatalf("prompt after the takeover: %v", err)
	}
}
