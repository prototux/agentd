package hermes

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/procscan"
	"github.com/prototux/agentd/internal/provider"
	"github.com/prototux/agentd/internal/testutil/fakehermes"
)

// Fixtures: testdata/hermes, written from docs/protocols/hermes.md, not captured (see its README).

func TestMain(m *testing.M) {
	if os.Getenv("AGENTD_FAKE") == "hermes" {
		fakehermes.Main()
	}
	os.Exit(m.Run())
}

const (
	fixtureID  = "20261123_101502_a1b2c3"
	untitledID = "20261122_181200_d4e5f6"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "hermes", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type env struct {
	fake *fakehermes.Server
	home string
	proc string
	a    *Adapter
	h    *hub.Hub
}

func newEnv(t *testing.T, configure ...func(*fakehermes.Server, *Options)) *env {
	t.Helper()
	e := &env{home: t.TempDir(), proc: t.TempDir()}
	e.fake = &fakehermes.Server{Home: e.home}
	opts := Options{Home: e.home, Bin: "hermes-not-here", TTL: time.Nanosecond, Retry: time.Millisecond,
		Proc: procscan.Scanner{Root: e.proc}, KeyDelay: time.Millisecond, StartTimeout: 10 * time.Second}
	for _, c := range configure {
		c(e.fake, &opts)
	}
	if err := e.fake.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.fake.Close)
	e.h = hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if _, ok, _ := e.a.Lookup(ctx, id); !ok {
			return nil, false, nil
		}
		f, err := e.a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, Retry: time.Millisecond})
	opts.Broker = approval.NewBroker(e.h)
	e.a = New(opts)
	a, h := e.a, e.h
	t.Cleanup(func() { a.Close(time.Second); h.Close() })
	return e
}

// addFixtures loads the stored list and the transcript fixture into the fake.
func (e *env) addFixtures(t *testing.T) {
	t.Helper()
	var list struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(fixture(t, "session-list-stored.json"), &list); err != nil {
		t.Fatal(err)
	}
	var page struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(fixture(t, "transcript.json"), &page); err != nil {
		t.Fatal(err)
	}
	for _, s := range list.Sessions {
		id := s["session_id"].(string)
		title, _ := s["title"].(string)
		cwd, _ := s["cwd"].(string)
		var rows []map[string]any
		if id == fixtureID {
			rows = page.Rows
		} else if p, ok := s["preview"].(string); ok {
			rows = []map[string]any{{"row_kind": "message", "role": "user", "text": p, "timestamp": s["last_active_at"]}}
		}
		e.fake.AddSession(id, title, cwd, s["started_at"].(float64), rows)
	}
}

func types(msgs []event.Message) string {
	var out []string
	for _, m := range msgs {
		s := m.Type()
		if st, ok := m.(event.Status); ok {
			s += ":" + st.State
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func all(h *hub.Hub, id string) []event.Message {
	var msgs []event.Message
	for _, e := range h.After(id, 0) {
		msgs = append(msgs, e.Msg)
	}
	return msgs
}

// until follows the session through the hub until ok has matched n messages.
func until(t *testing.T, h *hub.Hub, id string, ok func(event.Message) bool, n int) []event.Message {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.Touch(context.Background(), id)
		seen := 0
		msgs := all(h, id)
		for _, m := range msgs {
			if ok(m) {
				if seen++; seen == n {
					return msgs
				}
			}
		}
	}
	t.Fatalf("message never came: %s", types(all(h, id)))
	return nil
}

func is[T event.Message](m event.Message) bool { _, ok := m.(T); return ok }

func last[T event.Message](t *testing.T, msgs []event.Message) T {
	t.Helper()
	for i := len(msgs) - 1; i >= 0; i-- {
		if m, ok := msgs[i].(T); ok {
			return m
		}
	}
	var zero T
	t.Fatalf("no %T in %s", zero, types(msgs))
	return zero
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	if Available("hermes-not-here", filepath.Join(dir, "missing")) {
		t.Fatal("available without executable or home")
	}
	if !Available("hermes-not-here", dir) {
		t.Fatal("home directory not seen")
	}
}

func TestParseTranscriptFixture(t *testing.T) {
	var page transcriptPage
	if err := json.Unmarshal(fixture(t, "transcript.json"), &page); err != nil {
		t.Fatal(err)
	}
	p := NewParser(fixtureID)
	var msgs []event.Message
	for _, r := range page.Rows {
		msgs = append(msgs, p.Feed(r)...)
	}
	msgs = append(msgs, p.EndTurn(Outcome{Status: "complete"})...)
	want := "user_prompt status:busy text_delta tool_start tool_end text_delta notification result status:idle " +
		"user_prompt status:busy tool_start tool_end text_delta result status:idle"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	end := msgs[4].(event.ToolEnd)
	if end.Name != "terminal" || end.ToolID != "call_1" || end.Summary == "" || end.Detail.Output != "" {
		t.Fatalf("terminal row: %+v", end)
	}
	if w := msgs[12].(event.ToolEnd); w.Detail.Output != "Wrote 12 lines to CHANGELOG.md" {
		t.Fatalf("write_file content: %+v", w)
	}
	if d := msgs[5].(event.TextDelta); d.Text != "\n\n2 passed." {
		t.Fatalf("second text part: %q", d.Text)
	}
	r := msgs[7].(event.Result)
	if !r.Success || r.Text != "2 passed." || r.DurationMs == nil || *r.DurationMs != 12700 || r.Provider != Name {
		t.Fatalf("first result: %+v", r)
	}
	if len(page.Rows) == 0 || page.Rows[0].raw == nil {
		t.Fatal("raw rows not kept")
	}
}

func TestEventsFixture(t *testing.T) {
	sc := bufio.NewScanner(bytes.NewReader(fixture(t, "events.jsonl")))
	var frames []eventFrame
	for sc.Scan() {
		var f struct {
			Params eventFrame `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f.Params)
	}
	p, ok := decodePrompt(frames[3].Payload, "approval")
	if !ok || p.PromptID != "prm_51" || p.Command != "rm -rf build" || p.ExecutionGeneration != 3 || len(p.Choices) != 4 {
		t.Fatalf("approval: %+v", p)
	}
	q, ok := decodePrompt(frames[7].Payload, "clarify")
	if !ok || !q.MultiSelect || q.Question != "Which database?" || clarifyAnswer(q, "Postgres (Recommended), SQLite") != `["Postgres (Recommended)","SQLite"]` {
		t.Fatalf("clarify: %+v", q)
	}
	if o := parseOutcome(frames[9].Payload); o.Status != "complete" || o.Input == nil || *o.Input != 1200 || *o.Output != 85 {
		t.Fatalf("complete: %+v", o)
	}
	if o := parseOutcome(frames[10].Payload); o.Status != "error" || o.Error != "provider returned 529" {
		t.Fatalf("failed: %+v", o)
	}
	// Wrapped as {prompt: …}, the other reading of the payload.
	if p, ok := decodePrompt(json.RawMessage(`{"prompt":{"prompt_id":"x","choices":["once","deny"]}}`), "approval"); !ok || p.Kind != "approval" || p.PromptID != "x" {
		t.Fatalf("wrapped: %+v", p)
	}
}

// TestEventsDedup feeds the events fixture to an attached session: the replayed approval is asked once,
// the settle closes its card.
func TestEventsDedup(t *testing.T) {
	e := newEnv(t)
	g, err := e.a.gateway(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.a.adopt(g, fixtureID, snapshot{SessionID: fixtureID, ReplayEpoch: "e1", LastSequence: 39})
	sc := bufio.NewScanner(bytes.NewReader(fixture(t, "events.jsonl")))
	var frames []eventFrame
	for sc.Scan() {
		var f struct {
			Params eventFrame `json:"params"`
		}
		_ = json.Unmarshal(sc.Bytes(), &f)
		frames = append(frames, f.Params)
	}
	for _, f := range frames[:5] {
		e.a.onEvent(g, f)
	}
	waitFor(t, "the approval card", func() bool { return e.a.opts.Broker.Pending(fixtureID) })
	e.a.mu.Lock()
	n := len(e.a.asks)
	e.a.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d asks for one prompt", n)
	}
	e.a.onEvent(g, frames[5]) // approval.settled
	waitFor(t, "the card to close", func() bool { return !e.a.opts.Broker.Pending(fixtureID) })
	msgs := all(e.h, fixtureID)
	if r := last[event.PermissionResult](t, msgs); r.Decision != approval.Expired || r.ToolUseID != "prm_51" {
		t.Fatalf("closing result: %+v", r)
	}
	if got := e.a.generation(fixtureID); got != 3 {
		t.Fatalf("generation %d", got)
	}
	e.a.onEvent(g, frames[9])
	if o := e.a.takeOutcome(fixtureID); o.Status != "complete" || *o.Input != 1200 {
		t.Fatalf("outcome %+v", o)
	}
}

func TestDiscover(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	e.fake.SetExternal(untitledID, true, true)
	got, err := e.a.Discover(ctx, provider.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 { // the cron id with a '.' is no valid id
		t.Fatalf("%d sessions: %+v", len(got), got)
	}
	s := got[0]
	if s.ID != fixtureID || s.Title != "Fix login bug" || s.Cwd != "/work/hermes/app" || s.Liveness != provider.Ended || !s.Experimental ||
		s.Provider != Name || s.Drive.Prompt != provider.DriveNone || s.Updated.Unix() != 1763893100 {
		t.Fatalf("stored: %+v", s)
	}
	s = got[1]
	if s.ID != untitledID || s.Title != "explain the build script" || s.Liveness != provider.Terminal || s.Status != event.SessionBusy ||
		s.Drive.Prompt != provider.DriveNone {
		t.Fatalf("held by a terminal: %+v", s)
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{Cwd: "/work/hermes/lib"}); len(got) != 1 || got[0].ID != untitledID {
		t.Fatalf("cwd filter: %+v", got)
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{Limit: 1}); len(got) != 1 {
		t.Fatalf("limit: %+v", got)
	}
	if _, ok, err := e.a.Lookup(ctx, "20200101_000000_ffffff"); ok || err != nil {
		t.Fatalf("unknown id: %v %v", ok, err)
	}
	if s, ok, err := e.a.Lookup(ctx, fixtureID); !ok || err != nil || s.Title != "Fix login bug" {
		t.Fatalf("lookup: %+v %v %v", s, ok, err)
	}
	if info := e.a.Info(ctx); !info.Experimental {
		t.Fatalf("info %+v", info)
	}
	// The connection used the control socket, never the CLI, and the ticket once.
	if v := e.fake.Verbs(); len(v) != 2 || v[0] != "resolve-profile" || v[1] != "session-ticket" {
		t.Fatalf("control verbs %v", v)
	}
}

func TestPathFileAndNoGateway(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(f *fakehermes.Server, _ *Options) { f.PathFile = true })
	e.addFixtures(t)
	if got, err := e.a.Discover(ctx, provider.ListOptions{}); err != nil || len(got) != 2 {
		t.Fatalf("through gateway.sock.path: %v %v", got, err)
	}
	// A path file that is not 0600 is not trusted.
	os.Chmod(filepath.Join(e.home, "gateway.sock.path"), 0o644)
	e.fake.DropConnections()
	waitFor(t, "the connection to drop", func() bool { return e.a.current() == nil })
	if got, err := e.a.Discover(ctx, provider.ListOptions{}); err != nil || len(got) != 0 {
		t.Fatalf("untrusted path file: %v %v", got, err)
	}
	if _, err := e.a.Prompt(ctx, provider.PromptRequest{Text: "hi", Cwd: t.TempDir()}); !errors.Is(err, errNoGateway) {
		t.Fatalf("prompt without gateway: %v", err)
	}
	if h, err := e.a.History(ctx, fixtureID, 10); err != nil || len(h) != 0 {
		t.Fatalf("history without gateway: %v %v", h, err)
	}
}

func TestHistoryAndRaw(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	h, err := e.a.History(ctx, fixtureID, 3)
	if err != nil || len(h) != 3 || h[0].Role != "assistant" || h[1].Text != "now write the changelog" || h[2].Text != "Done: 2 passed." {
		t.Fatalf("history %+v %v", h, err)
	}
	raw, err := e.a.Raw(ctx, fixtureID, 2)
	if err != nil || len(raw) != 2 || !strings.Contains(string(raw[1].(json.RawMessage)), `"row_id":108`) {
		t.Fatalf("raw %v %v", raw, err)
	}
	if _, err := e.a.Raw(ctx, "20200101_000000_ffffff", 2); !errors.Is(err, provider.ErrNotFound) {
		t.Fatalf("raw unknown: %v", err)
	}
}

func TestFollow(t *testing.T) {
	e := newEnv(t, func(f *fakehermes.Server, _ *Options) { f.Fragment = true })
	e.addFixtures(t)
	msgs := until(t, e.h, fixtureID, is[event.Result], 2)
	if got := types(msgs); !strings.HasPrefix(got, "user_prompt status:busy text_delta tool_start tool_end text_delta notification result") {
		t.Fatalf("backlog %s", got)
	}
	// Another client's turn: it ends when the gateway stops running it.
	e.fake.SetExternal(fixtureID, true, true)
	e.fake.AppendRow(fixtureID, map[string]any{"role": "user", "text": "and the docs"})
	e.fake.AppendRow(fixtureID, map[string]any{"role": "assistant", "text": "Docs updated."})
	until(t, e.h, fixtureID, func(m event.Message) bool { d, ok := m.(event.TextDelta); return ok && d.Text == "Docs updated." }, 1)
	time.Sleep(50 * time.Millisecond)
	if n := strings.Count(types(all(e.h, fixtureID)), "result"); n != 2 {
		t.Fatalf("turn closed while running: %s", types(all(e.h, fixtureID)))
	}
	e.fake.SetExternal(fixtureID, true, false)
	msgs = until(t, e.h, fixtureID, is[event.Result], 3)
	if r := last[event.Result](t, msgs); r.Text != "Docs updated." || !r.Success {
		t.Fatalf("result %+v", r)
	}
	// A compaction resets the cursor: the follower reads again and shows only what is new.
	e.fake.Compact(fixtureID, []map[string]any{{"row_kind": "compaction", "role": "system", "row_id": 5000},
		{"role": "user", "text": "after compaction", "row_id": 5001}})
	msgs = until(t, e.h, fixtureID, func(m event.Message) bool { p, ok := m.(event.UserPrompt); return ok && p.Text == "after compaction" }, 1)
	if n := strings.Count(types(msgs), "user_prompt"); n != 4 {
		t.Fatalf("%d prompts after the reset (rows shown twice?): %s", n, types(msgs))
	}
}
