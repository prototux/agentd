package codex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

// Fixtures are written from docs/protocols/codex.md, not captured (testdata/codex/README.md).
const (
	legacyID    = "019a8c3e-5f1b-7d20-9a41-3c2b1e0f4a55"
	paginatedID = "019a8c40-1111-7222-8333-444455556666"
	execID      = "019a8c41-aaaa-7bbb-8ccc-dddddddddddd"
	subagentID  = "019a8c42-eeee-7fff-8000-111111111111"
)

func fixture(name string) string { return filepath.Join("..", "..", "testdata", "codex", name) }

func types(msgs []event.Message) string {
	var b []string
	for _, m := range msgs {
		t := m.Type()
		if s, ok := m.(event.Status); ok {
			t += ":" + s.State
		}
		b = append(b, t)
	}
	return strings.Join(b, " ")
}

func feed(t *testing.T, name string) []event.Message {
	t.Helper()
	lines, _, err := (&jsonl.Tailer{Path: fixture(name)}).Next()
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser("s")
	var msgs []event.Message
	for _, l := range lines {
		msgs = append(msgs, p.Feed(l)...)
	}
	return msgs
}

func TestParseLegacy(t *testing.T) {
	msgs := feed(t, "rollout-legacy.jsonl")
	want := "status:busy user_prompt tool_start tool_end tool_start tool_end text_delta result status:idle " +
		"status:busy user_prompt tool_start result status:idle"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if p := msgs[1].(event.UserPrompt); p.Text != "List the files" {
		t.Fatalf("prompt %q (the IDE prefix must go)", p.Text)
	}
	shell := msgs[3].(event.ToolEnd)
	if shell.Name != "shell" || shell.Summary != "ls" || shell.Detail.Output != "a.txt\nb.txt\n" {
		t.Fatalf("shell %+v", shell)
	}
	patch := msgs[5].(event.ToolEnd)
	if patch.Name != "apply_patch" || patch.Summary != "notes.txt" || !strings.HasPrefix(patch.Detail.Output, "Success.") {
		t.Fatalf("patch %+v", patch)
	}
	ok := msgs[7].(event.Result)
	if !ok.Success || ok.Text != "There are two files." || *ok.InputTokens != 1200 || *ok.OutputTokens != 40 || *ok.DurationMs != 4200 {
		t.Fatalf("result %+v", ok)
	}
	aborted := msgs[12].(event.Result)
	if aborted.Success || aborted.Text != "Interrupted by user" || *aborted.InputTokens != 1300 || *aborted.OutputTokens != 20 {
		t.Fatalf("aborted %+v", aborted)
	}
}

func TestParsePaginated(t *testing.T) {
	msgs := feed(t, "rollout-paginated.jsonl")
	// The legacy agent_message copy is ignored: paginated threads take answers from item_completed.
	want := "status:busy user_prompt tool_start tool_end text_delta result status:idle status:busy user_prompt"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if end := msgs[3].(event.ToolEnd); end.Name != "exec_command" || end.Summary != "go test ./pkg" || !strings.HasPrefix(end.Detail.Output, "ok") {
		t.Fatalf("tool %+v", end)
	}
	if d := msgs[4].(event.TextDelta); d.Text != "Fixed." {
		t.Fatalf("text %q", d.Text)
	}
	if r := msgs[5].(event.Result); !r.Success || r.Text != "Fixed." || *r.InputTokens != 900 {
		t.Fatalf("%+v", r)
	}
}

func TestIDFromName(t *testing.T) {
	for name, want := range map[string]string{
		"rollout-2026-11-23T10-15-00-" + legacyID + ".jsonl":          legacyID,
		"rollout-2026-11-23T10-15-00-" + legacyID + "_rollout2.jsonl": legacyID,
	} {
		if got := idFromName(name); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// codexHome lays the fixtures out as Codex does, oldest first, and returns CODEX_HOME.
func codexHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	day := filepath.Join(home, "sessions", "2026", "11", "23")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	for i, f := range []struct{ name, id string }{
		{"rollout-subagent.jsonl", subagentID}, {"rollout-exec.jsonl", execID},
		{"rollout-legacy.jsonl", legacyID}, {"rollout-paginated.jsonl", paginatedID},
	} {
		b, err := os.ReadFile(fixture(f.name))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(day, "rollout-2026-11-23T10-15-0"+strconv.Itoa(i)+"-"+f.id+".jsonl")
		os.WriteFile(p, b, 0o644)
		mod := base.Add(time.Duration(i) * time.Minute)
		os.Chtimes(p, mod, mod)
	}
	b, _ := os.ReadFile(fixture("session_index.jsonl"))
	os.WriteFile(filepath.Join(home, "session_index.jsonl"), b, 0o644)
	// A compressed rollout (§3.5) is skipped: no zstd in the standard library.
	os.WriteFile(filepath.Join(day, "rollout-2026-11-01T00-00-00-019a0000-0000-7000-8000-000000000000.jsonl.zst"), []byte("x"), 0o644)
	return home
}

func TestDiscover(t *testing.T) {
	a := New(Options{Home: codexHome(t), ProcTTL: time.Nanosecond})
	ctx := context.Background()
	list, err := a.Discover(ctx, provider.ListOptions{})
	if err != nil || len(list) != 2 {
		t.Fatalf("%d sessions, %v: %+v", len(list), err, list)
	}
	pag, leg := list[0], list[1]
	if pag.ID != paginatedID || pag.Title != "Fix the failing test" || pag.Cwd != "/work/other" {
		t.Fatalf("paginated %+v", pag)
	}
	if leg.ID != legacyID || leg.Title != "Files in proj" || leg.Liveness != provider.Ended || leg.Drive.Prompt != provider.DriveNone {
		t.Fatalf("legacy %+v (title from session_index.jsonl, last entry wins)", leg)
	}
	for _, s := range list {
		if !s.Experimental || s.Provider != Name || s.Status != event.SessionIdle {
			t.Fatalf("%+v", s)
		}
	}
	if l, _ := a.Discover(ctx, provider.ListOptions{Cwd: "/work/proj"}); len(l) != 1 || l[0].ID != legacyID {
		t.Fatalf("cwd filter %+v", l)
	}
	if l, _ := a.Discover(ctx, provider.ListOptions{Limit: 1}); len(l) != 1 || l[0].ID != paginatedID {
		t.Fatalf("limit %+v", l)
	}
	// Hidden from the list, still found by id.
	if s, ok, _ := a.Lookup(ctx, subagentID); !ok || s.ID != subagentID {
		t.Fatalf("lookup sub-agent %+v %v", s, ok)
	}
	if _, ok, _ := a.Lookup(ctx, "019a0000-0000-7000-8000-000000000000"); ok {
		t.Fatal("a compressed rollout was found")
	}
	if _, ok, _ := a.Lookup(ctx, "../../etc"); ok {
		t.Fatal("invalid id found")
	}
	info := a.Info(ctx)
	if !info.Experimental || info.Model != "gpt-5.5-codex" || info.Version != "0.171.0" || info.Email != "" {
		t.Fatalf("info %+v", info)
	}
	h, err := a.History(ctx, legacyID, 10)
	if err != nil || len(h) != 3 || h[0].Text != "List the files" || h[1].Role != "assistant" || h[2].Text != "Run the tests" {
		t.Fatalf("history %+v %v", h, err)
	}
	if raw, err := a.Raw(ctx, legacyID, 2); err != nil || len(raw) != 2 {
		t.Fatalf("raw %d %v", len(raw), err)
	}
	if _, err := a.Raw(ctx, "019a0000-0000-7000-8000-000000000001", 2); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("raw unknown: %v", err)
	}
}

func TestAvailable(t *testing.T) {
	if Available("/nonexistent/codex", filepath.Join(t.TempDir(), "none")) {
		t.Fatal("available without binary or data directory")
	}
	if !Available("/nonexistent/codex", t.TempDir()) {
		t.Fatal("a data directory alone makes it available (following)")
	}
	if !Available(os.Args[0], filepath.Join(t.TempDir(), "none")) {
		t.Fatal("an executable alone makes it available (hosting)")
	}
}

func TestParseLocks(t *testing.T) {
	b, err := os.ReadFile(fixture("proc-locks.txt"))
	if err != nil {
		t.Fatal(err)
	}
	locks := parseLocks(b)
	if len(locks) != 2 {
		t.Fatalf("%+v", locks)
	}
	if h := locks[1310723]; len(h) != 1 || h[0].pid != 4242 || h[0].major != 8 || h[0].minor != 2 {
		t.Fatalf("flock holder %+v (the blocked waiter holds nothing)", h)
	}
	if h := locks[42]; len(h) != 1 || h[0].pid != 5151 || h[0].major != 0x103 || h[0].minor != 5 {
		t.Fatalf("hex device %+v", h)
	}
}

// holdLock takes the thread's writer lock in this process, as a Codex writing it would.
func holdLock(t *testing.T, home, id string) (release func()) {
	t.Helper()
	dir := filepath.Join(home, "thread-writer-locks")
	os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, id+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
}

// TestLivenessFromWriterLock reads this process's flock back from the real /proc/locks.
func TestLivenessFromWriterLock(t *testing.T) {
	home := codexHome(t)
	a, _, _ := hostedAdapter(t, func(o *Options) { o.Home = home })
	ctx := context.Background()
	release := holdLock(t, home, legacyID)

	s, ok, _ := a.Lookup(ctx, legacyID)
	if !ok || s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveNone || s.PID != 0 {
		t.Fatalf("locked: %+v (this test binary is no codex TUI: nothing to type into)", s)
	}
	if o := a.liveness()[legacyID]; o.pid != os.Getpid() {
		t.Fatalf("owner %+v, want pid %d", o, os.Getpid())
	}
	for _, req := range []provider.PromptRequest{{Text: "x", SessionID: legacyID}, {Text: "x", SessionID: legacyID, Force: true}} {
		if _, err := a.Prompt(ctx, req); !errors.Is(err, provider.ErrSessionLive) || a.IsHosted(legacyID) {
			t.Fatalf("prompt to a live thread (force %v): %v", req.Force, err)
		}
	}
	var conflict provider.ConflictError
	if err := a.Interrupt(ctx, legacyID); !errors.As(err, &conflict) {
		t.Fatalf("interrupt: %v", err)
	}

	// Held by the shared daemon: watch only, and the 409 says why.
	os.MkdirAll(filepath.Join(home, "app-server-daemon"), 0o755)
	os.WriteFile(filepath.Join(home, "app-server-daemon", "app-server.pid"), []byte(`{"pid":`+strconv.Itoa(os.Getpid())+`}`), 0o644)
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID}); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "daemon") {
		t.Fatalf("daemon thread: %v", err)
	}
	if o := a.liveness()[legacyID]; !o.daemon || o.liveness != provider.Terminal {
		t.Fatalf("daemon owner %+v", o)
	}

	// Released: the lock file stays behind and means nothing.
	release()
	if s, _, _ := a.Lookup(ctx, legacyID); s.Liveness != provider.Ended {
		t.Fatalf("released: %+v", s)
	}
	// No lock table: a thread with a lock file may be live, so resuming needs force.
	a.opts.Locks = filepath.Join(t.TempDir(), "missing")
	if s, _, _ := a.Lookup(ctx, legacyID); s.Liveness != provider.Unknown {
		t.Fatalf("no /proc/locks: %+v", s)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID}); !errors.As(err, &conflict) {
		t.Fatalf("unknown liveness without force: %v", err)
	}
}

func TestFollowEndsTurnOfEndedThread(t *testing.T) {
	a := New(Options{Home: codexHome(t), ProcTTL: time.Nanosecond})
	f, err := a.Follow(context.Background(), paginatedID)
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := f.Poll(context.Background())
	if !strings.HasSuffix(types(msgs), "status:busy user_prompt") {
		t.Fatalf("backlog %s", types(msgs))
	}
	// Nothing new and no writer holds the thread: the open turn is closed.
	msgs, _ = f.Poll(context.Background())
	if types(msgs) != "result status:idle" {
		t.Fatalf("%s", types(msgs))
	}
	if _, err := a.Follow(context.Background(), "019a0000-0000-7000-8000-000000000009"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatal(err)
	}
}

// TestTmuxDriving: a codex TUI that writes its thread itself (no daemon) and runs in a tmux pane.
func TestTmuxDriving(t *testing.T) {
	home := codexHome(t)
	ctx := context.Background()
	holdLock(t, home, legacyID)
	// This process plays the TUI: "codex resume <id>", in the foreground of pane %7's terminal.
	proc := t.TempDir()
	pid := strconv.Itoa(os.Getpid())
	os.MkdirAll(filepath.Join(proc, pid), 0o755)
	os.WriteFile(filepath.Join(proc, pid, "cmdline"), []byte("codex\x00resume\x00"+legacyID+"\x00"), 0o644)
	os.WriteFile(filepath.Join(proc, pid, "stat"), []byte(pid+" (codex) S 1 "+pid+" "+pid+" 34817 "+pid+" 0\n"), 0o644)
	var calls []string
	tm := &inject.Tmux{Proc: procscan.Scanner{Root: proc}, TTYDev: func(string) (uint64, bool) { return 34817, true },
		Run: func(_ []byte, args ...string) ([]byte, error) {
			if args[0] == "list-panes" {
				return []byte("%7\t" + pid + "\tagentd-codex-x\t0\t/dev/pts/1\n"), nil
			}
			calls = append(calls, strings.Join(args, " "))
			return nil, nil
		}}
	a, _, _ := hostedAdapter(t, func(o *Options) {
		o.Home, o.Tmux, o.Proc, o.KeyDelay = home, tm, procscan.Scanner{Root: proc}, time.Millisecond
	})

	s, _, _ := a.Lookup(ctx, legacyID)
	if s.Liveness != provider.Terminal || s.Drive.Prompt != provider.DriveTmux || !s.Drive.CanAbort || s.Drive.CanApprove || s.PID != os.Getpid() {
		t.Fatalf("%+v", s)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "hello", SessionID: legacyID}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0] != "send-keys -t %7 -l -- hello" || calls[1] != "send-keys -t %7 Enter" {
		t.Fatalf("tmux calls %v", calls)
	}
	if err := a.Interrupt(ctx, legacyID); err != nil || calls[2] != "send-keys -t %7 Escape" {
		t.Fatalf("interrupt %v %v", err, calls)
	}
	var conflict provider.ConflictError
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID, Drive: provider.DriveInbox}); !errors.As(err, &conflict) {
		t.Fatalf("inbox: %v", err)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID, Force: true}); !errors.Is(err, provider.ErrSessionLive) {
		t.Fatalf("force: %v", err)
	}
	// A turn runs (an approval dialog may be open, and it is not in the rollout): no keys.
	path := a.metaPath(t, legacyID)
	fh, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	fh.WriteString(`{"timestamp":"2026-11-23T10:20:00.000Z","type":"event_msg","payload":{"type":"task_started","turn_id":"turn_3"}}` + "\n")
	fh.Close()
	if s, _, _ := a.Lookup(ctx, legacyID); s.Status != event.SessionBusy {
		t.Fatalf("busy: %+v", s)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "y", SessionID: legacyID}); !errors.As(err, &conflict) {
		t.Fatalf("typed during a turn: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("keys sent while unsafe: %v", calls)
	}
}

func (a *Adapter) metaPath(t *testing.T, id string) string {
	t.Helper()
	f, ok := a.find(id)
	if !ok {
		t.Fatalf("no rollout for %s", id)
	}
	return f.path
}

// fakeTUI puts a codex TUI process into a fake /proc: its argv, cwd and a stat line whose start time is
// boot time (btime in the fake /proc/stat).
func fakeTUI(t *testing.T, proc string, pid int, cwd string, args ...string) {
	t.Helper()
	dir := filepath.Join(proc, strconv.Itoa(pid))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644)
	p := strconv.Itoa(pid)
	os.WriteFile(filepath.Join(dir, "stat"), []byte(p+" (codex) S 1 "+p+" "+p+" 0 -1 0"+strings.Repeat(" 0", 15)+"\n"), 0o644)
	os.Remove(filepath.Join(dir, "cwd"))
	os.Symlink(cwd, filepath.Join(dir, "cwd"))
}

// TestLivenessWithoutWriterLock: an older Codex writes its thread without the writer lock. A TUI that holds
// no lock still keeps its thread from being resumed by a second process (S8).
func TestLivenessWithoutWriterLock(t *testing.T) {
	home := codexHome(t)
	ctx := context.Background()
	proc := t.TempDir()
	os.WriteFile(filepath.Join(proc, "stat"), []byte("cpu 0\nbtime "+strconv.FormatInt(time.Now().Add(-30*time.Minute).Unix(), 10)+"\n"), 0o644)
	a, _, _ := hostedAdapter(t, func(o *Options) { o.Home, o.Proc = home, procscan.Scanner{Root: proc} })
	live := func(id string) provider.Session {
		t.Helper()
		s, ok, err := a.Lookup(ctx, id)
		if !ok || err != nil {
			t.Fatalf("lookup %s: %v", id, err)
		}
		return s
	}

	// "codex resume <id>" names its thread: terminal, never resumed by agentd, force or not.
	fakeTUI(t, proc, 4001, "/work/proj", "codex", "resume", legacyID)
	if s := live(legacyID); s.Liveness != provider.Terminal || s.PID != 4001 {
		t.Fatalf("named: %+v", s)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID, Force: true}); !errors.Is(err, provider.ErrSessionLive) || a.IsHosted(legacyID) {
		t.Fatalf("forced prompt to a live thread: %v", err)
	}
	if s := live(paginatedID); s.Liveness != provider.Ended {
		t.Fatalf("other directory: %+v", s)
	}

	// A bare "codex" in the directory, started after the last write: the newest thread there may be the one
	// it resumed, so it needs force; the older ones are ended.
	os.RemoveAll(filepath.Join(proc, "4001"))
	fakeTUI(t, proc, 4002, "/work/proj", "codex")
	if s := live(legacyID); s.Liveness != provider.Unknown || s.PID != 0 {
		t.Fatalf("bare, nothing written since: %+v", s)
	}
	var conflict provider.ConflictError
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: legacyID}); !errors.As(err, &conflict) {
		t.Fatalf("unknown without force: %v", err)
	}
	if s := live(execID); s.Liveness != provider.Ended {
		t.Fatalf("older thread: %+v", s)
	}
	// Written since it started: that thread is surely its own.
	path := a.metaPath(t, legacyID)
	os.Chtimes(path, time.Now(), time.Now())
	if s := live(legacyID); s.Liveness != provider.Terminal || s.PID != 4002 {
		t.Fatalf("bare, written since: %+v", s)
	}

	// A TUI that holds a writer lock (a current Codex) tells which thread it writes: the others are ended.
	os.RemoveAll(filepath.Join(proc, "4002"))
	fakeTUI(t, proc, os.Getpid(), "/work/proj", "codex")
	holdLock(t, home, subagentID)
	if s := live(legacyID); s.Liveness != provider.Ended {
		t.Fatalf("lock-holding TUI: %+v", s)
	}
}
