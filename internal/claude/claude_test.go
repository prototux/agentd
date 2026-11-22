package claude

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/jsonl"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
)

const (
	tuiID      = "a7448cca-8ffd-457e-86d4-c2dfd4222c1f"
	headlessID = "940dc7b9-5cab-4882-bd8c-48810a788eb4"
	forkedID   = "00bb44b5-f73d-4dfd-b931-1cc093066851"
	tuiPID     = 504644
	tuiStart   = "5141234"
)

func fixture(name string) string { return filepath.Join("..", "..", "testdata", "claude", name) }

func parseAll(t *testing.T, path string) []event.Message {
	t.Helper()
	lines, _, err := (&jsonl.Tailer{Path: path}).Next()
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser("s")
	var out []event.Message
	for _, l := range lines {
		out = append(out, p.Feed(l)...)
	}
	return out
}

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

func TestParseTUISession(t *testing.T) {
	msgs := parseAll(t, fixture("transcripts/tui-session.jsonl"))
	got := types(msgs)
	// First turn: prompt, busy, text, result, idle.
	if !strings.HasPrefix(got, "user_prompt status:busy text_delta result status:idle user_prompt status:busy tool_start tool_end text_delta result status:idle") {
		t.Fatalf("sequence: %s", got)
	}
	var prompts, results, interrupts, peers int
	for _, m := range msgs {
		switch m := m.(type) {
		case event.UserPrompt:
			prompts++
		case event.Result:
			results++
			if !m.Success && m.Text == "Interrupted by user" {
				interrupts++
			}
			if m.InputTokens == nil || *m.InputTokens == 0 || m.OutputTokens == nil {
				t.Errorf("result without usage: %+v", m)
			}
		case event.Notification:
			if strings.HasPrefix(m.Title, "Message from") {
				peers++
				if strings.Contains(m.Message, "Another Claude session") || strings.Contains(m.Message, "This came from") {
					t.Errorf("peer preamble not stripped: %q", m.Message)
				}
			}
		case event.ToolEnd:
			if m.Name == "Bash" && m.Summary == "" {
				t.Errorf("Bash without summary: %+v", m)
			}
		}
	}
	if prompts != 5 || results != 7 || interrupts != 1 || peers != 2 {
		t.Fatalf("prompts=%d results=%d interrupts=%d peers=%d\n%s", prompts, results, interrupts, peers, got)
	}
	// Every turn is closed: the last message is idle.
	if last := msgs[len(msgs)-1].(event.Status); last.State != event.StateIdle {
		t.Fatalf("last: %+v", last)
	}
}

func TestParseHeadlessClosesTurnsAtNextPrompt(t *testing.T) {
	msgs := parseAll(t, fixture("transcripts/headless-resumed.jsonl"))
	// -p sessions have no turn_duration: a new prompt closes the previous turn, in order.
	for i, m := range msgs {
		if _, ok := m.(event.UserPrompt); ok && i > 0 {
			if prev, ok := msgs[i-1].(event.Status); !ok || prev.State != event.StateIdle {
				t.Fatalf("prompt %d not preceded by idle: %s", i, types(msgs[max(0, i-3):i+1]))
			}
		}
	}
	var stop bool
	for _, m := range msgs {
		if n, ok := m.(event.Notification); ok && n.Title == "Stop hook" && strings.Contains(n.Message, "PHONE") {
			stop = true
		}
	}
	if !stop {
		t.Fatal("Stop-hook feedback not shown")
	}
	// The last turn ("say ok") is still open: the transcript alone cannot tell it ended.
	p := NewParser("s")
	lines, _, _ := (&jsonl.Tailer{Path: fixture("transcripts/headless-resumed.jsonl")}).Next()
	for _, l := range lines {
		p.Feed(l)
	}
	if !p.InTurn() {
		t.Fatal("last -p turn should be open")
	}
	if got := types(p.EndTurn()); got != "result status:idle" {
		t.Fatalf("EndTurn: %s", got)
	}
}

func TestParseUsageCountedOncePerMessage(t *testing.T) {
	p := NewParser("s")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"hi"},"timestamp":"2026-11-22T10:00:00.000Z"}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"thinking","thinking":""}],"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100}}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"a"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100}}}`,
		`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"b"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100}}}`,
		`{"type":"system","subtype":"turn_duration","durationMs":1234}`,
	}
	var msgs []event.Message
	for _, l := range lines {
		msgs = append(msgs, p.Feed([]byte(l))...)
	}
	if got := types(msgs); got != "user_prompt status:busy text_delta text_delta result status:idle" {
		t.Fatalf("got %s", got)
	}
	if d := msgs[3].(event.TextDelta); d.Text != "\n\nb" {
		t.Fatalf("second text block not separated: %q", d.Text)
	}
	r := msgs[4].(event.Result)
	if *r.InputTokens != 110 || *r.OutputTokens != 5 || *r.DurationMs != 1234 || r.Text != "b" {
		t.Fatalf("result %+v in=%d out=%d", r, *r.InputTokens, *r.OutputTokens)
	}
}

func TestParseTasksAndCommands(t *testing.T) {
	p := NewParser("s")
	feed := func(l string) []event.Message { return p.Feed([]byte(l)) }
	feed(`{"type":"user","message":{"role":"user","content":"<command-name>/model</command-name>\n<command-args>haiku</command-args>"}}`)
	msgs := feed(`{"type":"assistant","message":{"id":"m","content":[{"type":"tool_use","id":"t1","name":"TaskCreate","input":{"subject":"Write tests","activeForm":"Writing tests"}}]}}`)
	msgs = append(msgs, feed(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"Task #1 created successfully: Write tests"}]}}`)...)
	msgs = append(msgs, feed(`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","id":"t2","name":"TaskUpdate","input":{"taskId":"1","status":"in_progress"}}]}}`)...)
	var progress []event.TaskProgress
	for _, m := range msgs {
		if tp, ok := m.(event.TaskProgress); ok {
			progress = append(progress, tp)
		}
	}
	if len(progress) != 2 || progress[1].Total != 1 || progress[1].Current != "Writing tests" {
		t.Fatalf("progress %+v (%s)", progress, types(msgs))
	}
	if out := feed(`{"type":"user","message":{"role":"user","content":"<local-command-stdout>Set model</local-command-stdout>"}}`); len(out) != 0 {
		t.Fatalf("local command output shown: %s", types(out))
	}
}

func TestProjectDir(t *testing.T) {
	if got := ProjectDir("/tmp/x.y/a_b"); got != "-tmp-x-y-a-b" {
		t.Fatal(got)
	}
}

// home builds a fake ~/.claude with the three fixture transcripts, a registry entry for the TUI
// session and a fake /proc in which its process runs.
func home(t *testing.T, status string) (*Adapter, string) {
	t.Helper()
	root := t.TempDir()
	claudeHome := filepath.Join(root, ".claude")
	proj := filepath.Join(claudeHome, "projects", ProjectDir("/work/spike/ws"))
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Add(-time.Hour)
	for i, f := range []struct{ name, id string }{{"forked", forkedID}, {"headless-resumed", headlessID}, {"tui-session", tuiID}} {
		b, err := os.ReadFile(fixture("transcripts/" + f.name + ".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(proj, f.id+".jsonl")
		os.WriteFile(p, b, 0o600)
		mt := base.Add(time.Duration(i) * time.Minute) // tui newest
		os.Chtimes(p, mt, mt)
	}
	// A subagent transcript must not be listed.
	os.MkdirAll(filepath.Join(proj, tuiID, "subagents"), 0o755)
	os.WriteFile(filepath.Join(proj, tuiID, "subagents", "agent-x.jsonl"), []byte(`{"type":"user"}`+"\n"), 0o600)

	sessions := filepath.Join(claudeHome, "sessions")
	os.MkdirAll(sessions, 0o700)
	reg := `{"pid":` + strconv.Itoa(tuiPID) + `,"sessionId":"` + tuiID + `","cwd":"/work/spike/ws","procStart":"` + tuiStart + `","kind":"interactive","status":"` + status + `","updatedAt":1795362500000}`
	os.WriteFile(filepath.Join(sessions, strconv.Itoa(tuiPID)+".json"), []byte(reg), 0o644)
	// A stale entry whose process is gone.
	os.WriteFile(filepath.Join(sessions, "999.json"), []byte(`{"pid":999,"sessionId":"`+headlessID+`","procStart":"1","status":"busy"}`), 0o644)

	proc := filepath.Join(root, "proc")
	dir := filepath.Join(proc, strconv.Itoa(tuiPID))
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "stat"), []byte(strconv.Itoa(tuiPID)+" (claude) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 "+tuiStart+" 0 0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cmdline"), []byte("/opt/claude-code/bin/claude\x00"), 0o644)
	os.WriteFile(filepath.Join(root, ".claude.json"), []byte(`{"oauthAccount":{"emailAddress":"user@example.org","organizationName":"Org","organizationType":"claude_max"}}`), 0o600)

	a := New(Options{Home: claudeHome, Proc: procscan.Scanner{Root: proc}, RegistryTTL: time.Nanosecond})
	return a, claudeHome
}

func TestDiscoverAndLiveness(t *testing.T) {
	a, _ := home(t, "busy")
	list, err := a.Discover(context.Background(), provider.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("got %d sessions: %+v", len(list), list)
	}
	tui := list[0]
	if tui.ID != tuiID || tui.Title != "Create t.txt" || tui.Cwd != "/work/spike/ws" || tui.Liveness != provider.Terminal ||
		tui.Status != event.SessionBusy || tui.PID != tuiPID || tui.Drive.Prompt != provider.DriveNone {
		t.Fatalf("tui session %+v", tui)
	}
	// The stale registry entry (dead pid) does not make the headless session live.
	for _, s := range list[1:] {
		if s.Liveness != provider.Ended || s.Status != event.SessionIdle {
			t.Fatalf("ended session %+v", s)
		}
	}
	if list[1].Title != "say hi" {
		t.Fatalf("first-prompt title: %q", list[1].Title)
	}
	if got, _ := a.Discover(context.Background(), provider.ListOptions{Limit: 1}); len(got) != 1 || got[0].ID != tuiID {
		t.Fatalf("limit: %+v", got)
	}
	if got, _ := a.Discover(context.Background(), provider.ListOptions{Cwd: "/elsewhere"}); len(got) != 0 {
		t.Fatalf("cwd filter: %+v", got)
	}
}

func TestLookupHistoryInfoAndRefusal(t *testing.T) {
	a, _ := home(t, "waiting")
	ctx := context.Background()
	s, ok, err := a.Lookup(ctx, tuiID)
	if err != nil || !ok || s.Status != event.SessionAwaiting || s.Liveness != provider.Terminal {
		t.Fatalf("lookup %+v %v %v", s, ok, err)
	}
	if _, ok, _ := a.Lookup(ctx, "../../etc/passwd"); ok {
		t.Fatal("path traversal accepted")
	}
	h, err := a.History(ctx, tuiID, 3)
	if err != nil || len(h) != 3 || h[2].Role != "assistant" || h[2].Text != "PING" {
		t.Fatalf("history %+v %v", h, err)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: tuiID}); err != provider.ErrSessionLive {
		t.Fatalf("prompt to a terminal session: %v", err)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "x", SessionID: headlessID}); err != errNoHosting {
		t.Fatalf("prompt to an ended session without a sink: %v", err)
	}
	info := a.Info(ctx)
	if info.Email != "user@example.org" || info.SubscriptionType != "max" || info.Version != "2.1.280" || info.Model == "" {
		t.Fatalf("info %+v", info)
	}
}

func TestFollowerBacklogThenLive(t *testing.T) {
	a, claudeHome := home(t, "idle")
	ctx := context.Background()
	f, _ := a.Follow(ctx, headlessID)
	backlog, err := f.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The ended session's open last turn is closed by the first poll.
	if got := types(backlog[len(backlog)-2:]); got != "result status:idle" {
		t.Fatalf("backlog end: %s", got)
	}
	// Live: append a prompt and a partial line.
	path := filepath.Join(claudeHome, "projects", ProjectDir("/work/spike/ws"), headlessID+".jsonl")
	fh, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(`{"type":"user","message":{"role":"user","content":"again"}}` + "\n" + `{"type":"assistant","message":{"id":"z","content":[{"type":"text","text":"par`)
	fh.Close()
	msgs, _ := f.Poll(ctx)
	if got := types(msgs); got != "user_prompt status:busy" {
		t.Fatalf("live: %s", got)
	}
	fh, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(`tial"}]}}` + "\n")
	fh.Close()
	// 10 s into the turn the ticker reports.
	f.(*follower).now = func() time.Time { return time.Now().Add(11 * time.Second) }
	msgs, _ = f.Poll(ctx)
	if got := types(msgs); got != "text_delta running_stats" {
		t.Fatalf("completed line: %s", got)
	}
	// No registry entry and no new lines: after the debounce the turn is closed.
	msgs, _ = f.Poll(ctx)
	if got := types(msgs); got != "result status:idle" {
		t.Fatalf("close: %s", got)
	}
}

func TestFollowerRegistryBusyWithoutPrompt(t *testing.T) {
	a, claudeHome := home(t, "idle")
	ctx := context.Background()
	f, _ := a.Follow(ctx, tuiID)
	if _, err := f.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	reg := filepath.Join(claudeHome, "sessions", strconv.Itoa(tuiPID)+".json")
	b, _ := os.ReadFile(reg)
	os.WriteFile(reg, []byte(strings.Replace(string(b), `"status":"idle"`, `"status":"busy"`, 1)), 0o644)
	var msgs []event.Message
	for range 2 {
		m, _ := f.Poll(ctx)
		msgs = append(msgs, m...)
	}
	if got := types(msgs); got != "status:busy" {
		t.Fatalf("busy from registry: %s", got)
	}
	os.WriteFile(reg, b, 0o644)
	msgs = nil
	for range 2 {
		m, _ := f.Poll(ctx)
		msgs = append(msgs, m...)
	}
	if got := types(msgs); got != "status:idle" {
		t.Fatalf("idle from registry: %s", got)
	}
}

// Without a registry entry, a claude process in the project directory makes live only the sessions
// written since it started, and Lookup agrees with Discover: an old session of that directory is not
// mapped to the process (a prompt would be typed into another conversation).
func TestUnregisteredFallback(t *testing.T) {
	a, claudeHome := home(t, "idle")
	os.Remove(filepath.Join(claudeHome, "sessions", strconv.Itoa(tuiPID)+".json"))
	proc := filepath.Join(filepath.Dir(claudeHome), "proc")
	os.Symlink("/work/spike/ws", filepath.Join(proc, strconv.Itoa(tuiPID), "cwd"))
	ticks, _ := strconv.ParseInt(tuiStart, 10, 64)
	boot := time.Now().Add(-30*time.Minute).Unix() - ticks/100 // started 30 min ago, after every transcript
	os.WriteFile(filepath.Join(proc, "stat"), []byte("btime "+strconv.FormatInt(boot, 10)+"\n"), 0o644)
	ctx := context.Background()

	s, _, _ := a.Lookup(ctx, headlessID)
	if s.Liveness != provider.Ended {
		t.Fatalf("old session mapped to the process: %+v", s)
	}
	// Nothing written since the start: the newest session counts as live, without a pid to type to.
	s, _, _ = a.Lookup(ctx, tuiID)
	if s.Liveness != provider.Terminal || s.PID != 0 || s.Drive.Prompt != provider.DriveNone {
		t.Fatalf("newest session %+v", s)
	}
	// Written since the start: an exact match.
	p := filepath.Join(claudeHome, "projects", ProjectDir("/work/spike/ws"), tuiID+".jsonl")
	os.Chtimes(p, time.Now(), time.Now())
	if s, _, _ = a.Lookup(ctx, tuiID); s.Liveness != provider.Terminal || s.PID != tuiPID {
		t.Fatalf("written session %+v", s)
	}
}

// History reads the transcript from the end: a long transcript gives its last entries, and a glob
// pattern is no session id.
func TestHistoryFromTheEndAndIDPatterns(t *testing.T) {
	a, claudeHome := home(t, "idle")
	p := filepath.Join(claudeHome, "projects", ProjectDir("/work/spike/ws"), headlessID+".jsonl")
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	pad := strings.Repeat("x", 1000)
	for i := 0; i < 600; i++ { // ~600 KB: beyond the first window
		f.WriteString(`{"type":"user","message":{"role":"user","content":"prompt ` + strconv.Itoa(i) + " " + pad + `"}}` + "\n")
	}
	f.WriteString(`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"last answer"}]}}` + "\n")
	f.Close()
	h, err := a.History(context.Background(), headlessID, 3)
	if err != nil || len(h) != 3 || h[2].Text != "last answer" || !strings.HasPrefix(h[0].Text, "prompt 598 ") {
		t.Fatalf("%d entries, %v", len(h), err)
	}
	if _, ok, _ := a.Lookup(context.Background(), "[9]"+headlessID[1:]); ok {
		t.Fatal("a glob pattern matched a session")
	}
}
