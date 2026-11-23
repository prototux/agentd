package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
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
	"github.com/prototux/agentd/internal/testutil/fakeopencode"
)

// Fixtures: testdata/opencode, written from docs/protocols/opencode.md, not captured (see its README).

func TestMain(m *testing.M) {
	if os.Getenv("AGENTD_FAKE") == "opencode" {
		fakeopencode.Main()
	}
	os.Exit(m.Run())
}

const (
	sharedPID  = 4242
	sharedPass = "pw-test"
	fixtureID  = "ses_4f2a1c0b9e7d3AbCdEfGhIjKlMnO"
	untitledID = "ses_4f2a1c0b9e7d4PqRsTuVwXyZaBcD"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "opencode", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// writeService writes service.json the way the shared service does (§2): from the fixture, pointed at url.
func writeService(t *testing.T, state, url string, pid int, password, version string) {
	t.Helper()
	var f map[string]any
	if err := json.Unmarshal(fixture(t, "service.json"), &f); err != nil {
		t.Fatal(err)
	}
	f["url"], f["pid"], f["password"], f["version"] = url, pid, password, version
	b, _ := json.Marshal(f)
	if err := os.WriteFile(filepath.Join(state, "service.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

type env struct {
	a     *Adapter
	h     *hub.Hub
	fake  *fakeopencode.Server
	state string
	proc  string // fake /proc root
}

// newEnv runs the fake as the user's shared service (an in-process HTTP server plus its service.json)
// and an adapter that reads it, with an empty process table.
func newEnv(t *testing.T, configure ...func(*Options)) *env {
	t.Helper()
	e := &env{fake: &fakeopencode.Server{Password: sharedPass, PID: sharedPID, Heartbeat: 50 * time.Millisecond},
		state: t.TempDir(), proc: t.TempDir()}
	ts := httptest.NewServer(e.fake)
	t.Cleanup(ts.Close)
	writeService(t, e.state, ts.URL, sharedPID, sharedPass, fakeopencode.Version)
	e.attach(t, configure...)
	return e
}

// attach makes the env's adapter and hub (a second one on the same fake: another agentd).
func (e *env) attach(t *testing.T, configure ...func(*Options)) {
	t.Helper()
	e.h = hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if _, ok, _ := e.a.Lookup(ctx, id); !ok {
			return nil, false, nil
		}
		f, err := e.a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, Retry: time.Millisecond})
	opts := Options{StateDir: e.state, DataDir: t.TempDir(), Proc: procscan.Scanner{Root: e.proc}, ProcTTL: time.Nanosecond,
		Broker: approval.NewBroker(e.h), Bin: "opencode-not-here", StartTimeout: 10 * time.Second, KeyDelay: time.Millisecond}
	for _, c := range configure {
		c(&opts)
	}
	a, h := New(opts), e.h
	e.a = a
	t.Cleanup(func() { a.Close(2 * time.Second); h.Close() })
}

// addFixtures loads session-list.json (and the log of the fixture session) into the fake.
func (e *env) addFixtures(t *testing.T) {
	t.Helper()
	var list struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(fixture(t, "session-list.json"), &list); err != nil {
		t.Fatal(err)
	}
	var msgs struct {
		Data []json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(fixture(t, "messages.json"), &msgs)
	for i := len(list.Data) - 1; i >= 0; i-- { // the fake lists newest added first
		info := list.Data[i]
		var events, messages []json.RawMessage
		if info["id"] == fixtureID {
			events = logLines(t)
			for j := len(msgs.Data) - 1; j >= 0; j-- {
				messages = append(messages, msgs.Data[j])
			}
		}
		e.fake.AddSession(info, events, messages)
	}
}

func logLines(t *testing.T) []json.RawMessage {
	var out []json.RawMessage
	sc := bufio.NewScanner(bytes.NewReader(fixture(t, "session-log.jsonl")))
	for sc.Scan() {
		out = append(out, json.RawMessage(append([]byte(nil), sc.Bytes()...)))
	}
	return out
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
	h.Touch(context.Background(), id)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.Touch(context.Background(), id)
		msgs := all(h, id)
		seen := 0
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

func TestServiceRegistration(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if e.a.shared(ctx) == nil {
		t.Fatal("valid service.json not used")
	}
	url := e.a.shared(ctx).url
	cases := []struct {
		name     string
		pid      int
		password string
		version  string
	}{
		{"stale pid", sharedPID + 1, sharedPass, fakeopencode.Version},
		{"stale version", sharedPID, sharedPass, "2.3.1"},
		{"wrong password", sharedPID, "nope", fakeopencode.Version},
	}
	for _, c := range cases {
		writeService(t, e.state, url, c.pid, c.password, c.version)
		e.a.svc = serviceCache{} // the file's mtime may not change within the test
		if e.a.shared(ctx) != nil {
			t.Errorf("%s: service used", c.name)
		}
	}
	// A V1 server (no V2 API) is refused rather than guessed at.
	e.fake.Version = "1.19.6"
	writeService(t, e.state, url, sharedPID, sharedPass, "")
	e.a.svc = serviceCache{}
	if e.a.shared(ctx) != nil {
		t.Error("V1 server used")
	}
	os.Remove(filepath.Join(e.state, "service.json"))
	e.a.svc = serviceCache{}
	if s, err := e.a.Discover(ctx, provider.ListOptions{}); err != nil || len(s) != 0 {
		t.Fatalf("no service: %v %v", s, err)
	}
	if info := e.a.Info(ctx); !info.Experimental || info.Version != "" {
		t.Fatalf("info without a server: %+v", info)
	}
}

func TestDiscoverAndLookup(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	got, err := e.a.Discover(ctx, provider.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The child (subagent) session and the archived one are not listed.
	if len(got) != 2 || got[0].ID != fixtureID || got[1].ID != untitledID {
		t.Fatalf("%+v", got)
	}
	s := got[0]
	if s.Provider != Name || s.Title != "Fix parseToken" || s.Cwd != "/work/proj" || !s.Experimental ||
		s.Updated.UnixMilli() != 1763900090000 || s.Liveness != provider.Hosted || s.Status != event.SessionIdle ||
		s.Drive != (provider.Drive{Prompt: provider.DriveHosted, CanApprove: true, CanAnswer: true, CanAbort: true}) {
		t.Fatalf("%+v", s)
	}
	if got[1].Title != untitled || got[1].Cwd != "/work/proj/pkg/x" {
		t.Fatalf("untitled: %+v", got[1])
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{Limit: 1}); len(got) != 1 {
		t.Fatalf("limit: %v", got)
	}
	if got, _ := e.a.Discover(ctx, provider.ListOptions{Cwd: "/work/old"}); len(got) != 0 {
		t.Fatalf("cwd: %v", got)
	}

	e.fake.SetBusy(fixtureID, true)
	if s, ok, err := e.a.Lookup(ctx, fixtureID); !ok || err != nil || s.Status != event.SessionBusy {
		t.Fatalf("busy: %+v %v %v", s, ok, err)
	}
	// A child session is found by id.
	if _, ok, _ := e.a.Lookup(ctx, "ses_4f2a1c0b9e7d5ChIlDsEsSiOnXyZ"); !ok {
		t.Fatal("child not found by id")
	}
	if _, ok, err := e.a.Lookup(ctx, "ses_unknown"); ok || err != nil {
		t.Fatalf("unknown: %v %v", ok, err)
	}
	// Ids of other agents never reach opencode.
	before := len(e.fake.Requests())
	for _, id := range []string{"0b8e4c1a-1111-4222-8333-944445555666", "ses_bad*id"} {
		if _, ok, err := e.a.Lookup(ctx, id); ok || err != nil {
			t.Fatalf("%s: %v %v", id, ok, err)
		}
	}
	if n := len(e.fake.Requests()); n != before {
		t.Fatalf("foreign ids sent to opencode: %d calls", n-before)
	}
}

func TestParserFixture(t *testing.T) {
	p := NewParser(fixtureID)
	var msgs []event.Message
	for _, l := range logLines(t) {
		var env envelope
		if err := json.Unmarshal(l, &env); err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, p.Feed(env)...)
	}
	want := "user_prompt status:busy status:think_start status:think_end tool_start tool_end text_delta result status:idle " +
		"user_prompt status:busy notification tool_start tool_end result status:idle"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if p := msgs[0].(event.UserPrompt); p.Text != "Fix the parseToken test" {
		t.Fatalf("%+v", p)
	}
	end := msgs[5].(event.ToolEnd)
	if end.Name != "shell" || end.ToolID != "call_1" || end.Summary != "go test ./..." || !strings.HasPrefix(end.Detail.Output, "ok") {
		t.Fatalf("%+v", end)
	}
	r := msgs[7].(event.Result)
	if !r.Success || r.Text != "The tests pass now." || *r.CostUsd != 0.006 || *r.InputTokens != 1200 || *r.OutputTokens != 180 ||
		*r.DurationMs != 11000 || r.Provider != Name || r.SessionID != fixtureID {
		t.Fatalf("%+v", r)
	}
	if n := msgs[11].(event.Notification); n.Title != "Retrying" || n.Message != "rate limited" {
		t.Fatalf("%+v", n)
	}
	if end := msgs[13].(event.ToolEnd); end.Name != "edit" || !strings.Contains(end.Detail.Output, "rejected") || end.Summary != "/work/proj/token.go" {
		t.Fatalf("%+v", end)
	}
	if r := msgs[14].(event.Result); r.Success || r.Text != "Interrupted by user" {
		t.Fatalf("%+v", r)
	}
}

// TestFollow reads the durable log in both readings of its framing, then only what is new.
func TestFollow(t *testing.T) {
	for _, payloadOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("payloadOnly=", payloadOnly), func(t *testing.T) {
			e := newEnv(t)
			e.fake.PayloadOnlyLog = payloadOnly
			e.addFixtures(t)
			msgs := until(t, e.h, fixtureID, is[event.Result], 2)
			if got := types(msgs); !strings.HasPrefix(got, "user_prompt status:busy status:think_start") || strings.Count(got, "result") != 2 {
				t.Fatalf("%s", got)
			}
			// New activity (another client's turn) appears once.
			e.fake.Emit(fixtureID, "session.inbox.enqueued", map[string]any{"item": map[string]any{"type": "user", "payload": map[string]any{"text": "third"}}})
			e.fake.Emit(fixtureID, "session.text.ended", map[string]any{"text": "done"})
			e.fake.Emit(fixtureID, "session.execution.succeeded", map[string]any{})
			msgs = until(t, e.h, fixtureID, is[event.Result], 3)
			if n := strings.Count(types(msgs), "user_prompt"); n != 3 {
				t.Fatalf("prompts replayed or lost: %s", types(msgs))
			}
			if r := last[event.Result](t, msgs); !r.Success || r.Text != "done" {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// TestFollowWithoutLog: a server without the experimental log endpoint is followed from its messages.
func TestFollowWithoutLog(t *testing.T) {
	e := newEnv(t)
	e.fake.NoLog = true
	e.addFixtures(t)
	msgs := until(t, e.h, fixtureID, is[event.Result], 2)
	want := "user_prompt status:busy tool_start tool_end text_delta result status:idle user_prompt status:busy tool_start tool_end result status:idle"
	if got := types(msgs); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if r := msgs[5].(event.Result); !r.Success || r.Text != "The tests pass now." {
		t.Fatalf("%+v", r)
	}
}

func TestHistoryRawInfo(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.addFixtures(t)
	h, err := e.a.History(ctx, fixtureID, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []provider.HistoryEntry{{Role: "user", Text: "Fix the parseToken test"}, {Role: "assistant", Text: "The tests pass now."},
		{Role: "user", Text: "Now refactor it"}}
	if fmt.Sprint(h) != fmt.Sprint(want) {
		t.Fatalf("%v", h)
	}
	if h, _ := e.a.History(ctx, fixtureID, 1); len(h) != 1 || h[0].Text != "Now refactor it" {
		t.Fatalf("limit: %v", h)
	}
	raw, err := e.a.Raw(ctx, fixtureID, 2)
	if err != nil || len(raw) != 2 || !strings.Contains(string(raw[1].(json.RawMessage)), `"type":"idle"`) {
		t.Fatalf("raw %v %v", raw, err)
	}
	if info := e.a.Info(ctx); !info.Experimental || info.Version != fakeopencode.Version || info.Model != "fake/fake-model" {
		t.Fatalf("%+v", info)
	}
}

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	if Available("opencode-not-here", filepath.Join(dir, "missing")) {
		t.Fatal("available without binary or data")
	}
	if !Available("opencode-not-here", dir) {
		t.Fatal("data dir not seen")
	}
	if !Available(os.Args[0], filepath.Join(dir, "missing")) {
		t.Fatal("binary not seen")
	}
}

func TestDecodeFrame(t *testing.T) {
	// The global stream's documented framing: data lines only, comments, server.connected first (§4b).
	var got []string
	err := readSSE(bytes.NewReader(fixture(t, "event-stream.txt")), func(f sseFrame) bool {
		e, ok := decodeFrame(f)
		if ok {
			got = append(got, e.Type)
		}
		return true
	})
	if err != nil || strings.Join(got, " ") != "server.connected session.text.delta permission.replied" {
		t.Fatalf("%v %v", got, err)
	}
	e, ok := decodeFrame(sseFrame{id: "7", event: "session.text.ended", data: []byte(`{"text":"x"}`)})
	if s, numbered := e.seq(); !ok || e.Type != "session.text.ended" || s != 7 || !numbered {
		t.Fatalf("payload-only frame: %+v", e)
	}
	// An aggregate's first event is seq 0 (bus.ts), which is a sequence number, not "none".
	e, ok = decodeFrame(sseFrame{id: "0", event: "session.created", data: []byte(`{"sessionID":"ses_1"}`)})
	if s, numbered := e.seq(); !ok || s != 0 || !numbered {
		t.Fatalf("seq 0: %+v", e)
	}
	if _, numbered := (envelope{Type: "x"}).seq(); numbered {
		t.Fatal("an event without durable is numbered")
	}
	e, ok = decodeFrame(sseFrame{event: "log.synced", data: []byte(`{"aggregateID":"ses_1","seq":9}`)})
	if !ok || e.Type != "log.synced" || *e.Seq != 9 {
		t.Fatalf("marker: %+v", e)
	}
}

// TestApprovalFixtures: the documented request shapes become what the phone shows and answers.
func TestApprovalFixtures(t *testing.T) {
	var perm struct {
		Data permRequest `json:"data"`
	}
	if err := json.Unmarshal(fixture(t, "permission-asked.json"), &perm); err != nil {
		t.Fatal(err)
	}
	if in := permInput(perm.Data); in["command"] != "git push origin main" || perm.Data.Source.ID != "call_9" || len(perm.Data.Save) != 1 {
		t.Fatalf("%+v %+v", perm.Data, in)
	}
	edit := permRequest{Action: "edit", Resources: []string{"a.go"}, Metadata: map[string]any{"filepath": "/w/a.go"}}
	if in := permInput(edit); in["path"] != "/w/a.go" {
		t.Fatalf("%v", in)
	}
	var fc struct {
		Data struct {
			Form form `json:"form"`
		} `json:"data"`
	}
	if err := json.Unmarshal(fixture(t, "form-created.json"), &fc); err != nil {
		t.Fatal(err)
	}
	qs, fields := formQuestions(fc.Data.Form)
	if len(qs) != 2 || qs[0].Question != "Tea or coffee?" || qs[0].Header != "Beverage" || qs[0].Options[1].Description != "Hot beans" ||
		qs[0].MultiSelect || !qs[1].MultiSelect {
		t.Fatalf("%+v", qs)
	}
	if v := fieldValue(fields["Tea or coffee?"], "Coffee"); v != "Coffee" {
		t.Fatalf("%v", v)
	}
	if v := fieldValue(fields["Tea or coffee?"], "Green tea, please"); v != "Green tea, please" { // custom answer
		t.Fatalf("%v", v)
	}
	if v := fmt.Sprint(fieldValue(fields["Which extras?"], "Milk, Sugar")); v != "[Milk Sugar]" {
		t.Fatalf("%v", v)
	}
}

// TestFollowFromSeqZero: an aggregate's first durable event has seq 0 and after= is exclusive, so the first
// read must not send after=0 (that event would be lost).
func TestFollowFromSeqZero(t *testing.T) {
	for _, payloadOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("payloadOnly=", payloadOnly), func(t *testing.T) {
			e := newEnv(t)
			e.fake.PayloadOnlyLog = payloadOnly
			now := time.Now().UnixMilli()
			ev := func(typ string, data any) json.RawMessage {
				b, _ := json.Marshal(map[string]any{"type": typ, "data": data})
				return b
			}
			e.fake.AddSession(map[string]any{"id": fixtureID, "title": "t", "location": map[string]any{"directory": "/w"},
				"time": map[string]any{"created": now, "updated": now}}, []json.RawMessage{
				ev("session.inbox.enqueued", map[string]any{"sessionID": fixtureID, "inboxID": "msg_1",
					"item": map[string]any{"type": "user", "payload": map[string]any{"text": "first"}, "delivery": "steer"}}),
				ev("session.execution.started", map[string]any{}),
				ev("session.text.ended", map[string]any{"text": "ok"}),
				ev("session.execution.succeeded", map[string]any{}),
			}, nil)
			msgs := until(t, e.h, fixtureID, is[event.Result], 1)
			if got := types(msgs); got != "user_prompt status:busy text_delta result status:idle" {
				t.Fatalf("%s", got)
			}
			if q := lastRequest(t, e.fake, "GET", "/api/experimental/session/"+fixtureID+"/log").Query; strings.Contains(q, "after=-") {
				t.Fatalf("query %q", q)
			}
		})
	}
}

// TestParserInbox: queued prompts (delivery "queue") show when delivered, not when cancelled, and a queued
// one switched to steer joins the running turn.
func TestParserInbox(t *testing.T) {
	p := NewParser("ses_x")
	feed := func(typ string, data map[string]any) []event.Message {
		b, _ := json.Marshal(data)
		return p.Feed(envelope{Type: typ, Data: b})
	}
	enqueue := func(id, text, delivery string) []event.Message {
		return feed("session.inbox.enqueued", map[string]any{"inboxID": id,
			"item": map[string]any{"type": "user", "payload": map[string]any{"text": text}, "delivery": delivery}})
	}
	var msgs []event.Message
	msgs = append(msgs, enqueue("msg_1", "one", "steer")...)
	msgs = append(msgs, feed("session.execution.started", nil)...)
	msgs = append(msgs, enqueue("msg_2", "queued", "queue")...)
	msgs = append(msgs, enqueue("msg_3", "dropped", "queue")...)
	msgs = append(msgs, enqueue("msg_4", "switched", "queue")...)
	msgs = append(msgs, feed("session.inbox.cancelled", map[string]any{"inboxID": "msg_3"})...)
	msgs = append(msgs, feed("session.inbox.delivery.changed", map[string]any{"inboxID": "msg_4", "delivery": "steer"})...)
	msgs = append(msgs, feed("session.execution.succeeded", nil)...)
	msgs = append(msgs, feed("session.execution.started", nil)...)
	msgs = append(msgs, feed("session.inbox.delivered", map[string]any{"inboxID": "msg_2"})...)
	msgs = append(msgs, feed("session.inbox.delivered", map[string]any{"inboxID": "msg_3"})...)
	var texts []string
	for _, m := range msgs {
		if u, ok := m.(event.UserPrompt); ok {
			texts = append(texts, u.Text)
		}
	}
	if got := types(msgs); got != "user_prompt status:busy user_prompt result status:idle status:busy user_prompt" ||
		strings.Join(texts, "|") != "one|switched|queued" {
		t.Fatalf("%s %q", got, texts)
	}
}
