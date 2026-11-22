package pi

import (
	"bytes"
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

const fixtureID = "01a203fb-731e-721f-9a0b-b975d8ea4f23"

func fixture() string { return filepath.Join("..", "..", "testdata", "pi", "session.jsonl") }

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

func TestParseSession(t *testing.T) {
	lines, _, err := (&jsonl.Tailer{Path: fixture()}).Next()
	if err != nil {
		t.Fatal(err)
	}
	p := NewParser("s")
	var msgs []event.Message
	for _, l := range lines {
		msgs = append(msgs, p.Feed(l)...)
	}
	want := "user_prompt status:busy tool_start tool_end text_delta result status:idle " +
		"user_prompt status:busy tool_start tool_end result status:idle"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	end := msgs[3].(event.ToolEnd)
	if end.Name != "bash" || end.Summary != "echo hi" || end.Detail.Output != "hi\n" {
		t.Fatalf("tool_end %+v", end)
	}
	ok := msgs[5].(event.Result)
	if !ok.Success || ok.Text != "done" || *ok.InputTokens != 20 || ok.CostUsd == nil {
		t.Fatalf("result %+v", ok)
	}
	aborted := msgs[11].(event.Result)
	if aborted.Success || aborted.Text != "This operation was aborted" {
		t.Fatalf("aborted %+v", aborted)
	}
}

// piHome lays out ~/.pi/agent/sessions with the fixture and, when live, a pi process in that cwd.
func piHome(t *testing.T, live bool) *Adapter {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "agent", "sessions", "--work-spike-ws--")
	os.MkdirAll(dir, 0o755)
	b, _ := os.ReadFile(fixture())
	os.WriteFile(filepath.Join(dir, "2026-11-22T15-59-00-383Z_"+fixtureID+".jsonl"), b, 0o600)
	proc := filepath.Join(root, "proc")
	os.MkdirAll(proc, 0o755)
	if live {
		pd := filepath.Join(proc, "4242")
		os.MkdirAll(pd, 0o755)
		os.WriteFile(filepath.Join(pd, "stat"), []byte("4242 (node) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 77 0 0\n"), 0o644)
		os.WriteFile(filepath.Join(pd, "cmdline"), []byte("node\x00/usr/bin/pi\x00"), 0o644)
		os.Symlink("/work/spike/ws", filepath.Join(pd, "cwd"))
	}
	return New(Options{Dir: filepath.Join(root, "agent"), Proc: procscan.Scanner{Root: proc}})
}

func TestDiscover(t *testing.T) {
	a := piHome(t, false)
	list, err := a.Discover(context.Background(), provider.ListOptions{Limit: 5})
	if err != nil || len(list) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
	s := list[0]
	if s.ID != fixtureID || s.Cwd != "/work/spike/ws" || s.Title != "run this bash command: echo hi" || s.Liveness != provider.Ended || s.Provider != "pi" {
		t.Fatalf("session %+v", s)
	}
	h, _ := a.History(context.Background(), fixtureID, 10)
	if len(h) != 3 || h[1].Text != "done" {
		t.Fatalf("history %+v", h)
	}
}

func TestLiveByCwd(t *testing.T) {
	a := piHome(t, true)
	s, ok, _ := a.Lookup(context.Background(), fixtureID)
	if !ok || s.Liveness != provider.Terminal || s.PID != 4242 || s.Status != event.SessionIdle {
		t.Fatalf("live %+v", s)
	}
	if _, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "x", SessionID: fixtureID}); err != provider.ErrSessionLive {
		t.Fatalf("prompt: %v", err)
	}
	// S8: force never hosts a session that runs in a terminal, even where agentd could host.
	a.opts.Sink, a.opts.Bin = nopSink{}, "/nonexistent/pi"
	if _, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "x", SessionID: fixtureID, Force: true}); err != provider.ErrSessionLive {
		t.Fatalf("force: %v", err)
	}
	if a.IsHosted(fixtureID) {
		t.Fatal("hosted")
	}
}

type nopSink struct{}

func (nopSink) Publish(string, ...event.Message) {}
func (nopSink) Touch(context.Context, string)    {}

func TestIDFromName(t *testing.T) {
	if got := idFromName("/x/2026-11-22T15-59-00-383Z_" + fixtureID + ".jsonl"); got != fixtureID {
		t.Fatal(got)
	}
}

// Two sessions of the live process's directory were written since it started: either may be its
// own, so both are live, and neither gets its pane nor is resumed (a second writer would fork it).
func TestLiveByCwdAmbiguous(t *testing.T) {
	a := piHome(t, true)
	root := filepath.Dir(a.opts.Dir)
	// The process started an hour ago (btime and start ticks), both sessions are newer.
	boot := time.Now().Add(-2 * time.Hour).Unix()
	os.WriteFile(filepath.Join(root, "proc", "stat"), []byte("btime "+strconv.FormatInt(boot, 10)+"\n"), 0o644)
	os.WriteFile(filepath.Join(root, "proc", "4242", "stat"), []byte("4242 (node) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 360000 0 0\n"), 0o644)
	dir := filepath.Join(a.sessionsDir(), "--work-spike-ws--")
	second := "019d0000-0000-7000-8000-000000000002"
	b, _ := os.ReadFile(fixture())
	b = bytes.Replace(b, []byte(fixtureID), []byte(second), 1)
	os.WriteFile(filepath.Join(dir, "2026-11-22T16-00-00-000Z_"+second+".jsonl"), b, 0o600)
	for _, id := range []string{fixtureID, second} {
		s, ok, _ := a.Lookup(context.Background(), id)
		if !ok || s.Liveness != provider.Terminal || s.PID != 0 {
			t.Fatalf("%s: %+v", id, s)
		}
		if _, err := a.Prompt(context.Background(), provider.PromptRequest{Text: "x", SessionID: id}); err != provider.ErrSessionLive {
			t.Fatalf("prompt to %s: %v", id, err)
		}
	}
}
