package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/provider"
)

const token = "0123456789abcdef0123456789abcdef"

// fake is an adapter with fixed sessions; its follower returns a fixed backlog once.
type fake struct {
	name     string
	sessions []provider.Session
}

func (f *fake) Name() string { return f.name }
func (f *fake) Discover(_ context.Context, o provider.ListOptions) ([]provider.Session, error) {
	out := f.sessions
	if o.Limit > 0 && len(out) > o.Limit {
		out = out[:o.Limit]
	}
	return out, nil
}
func (f *fake) Lookup(_ context.Context, id string) (provider.Session, bool, error) {
	for _, s := range f.sessions {
		if s.ID == id {
			return s, true, nil
		}
	}
	return provider.Session{}, false, nil
}
func (f *fake) Follow(context.Context, string) (provider.Follower, error) { return &once{}, nil }
func (f *fake) History(context.Context, string, int) ([]provider.HistoryEntry, error) {
	return []provider.HistoryEntry{{Role: "user", Text: "hi"}, {Role: "assistant", Text: "hello"}}, nil
}
func (f *fake) Raw(context.Context, string, int) ([]any, error) {
	return []any{map[string]string{"type": "user"}}, nil
}
func (f *fake) Info(context.Context) provider.Info {
	return provider.Info{Email: "user@example.org", Model: "claude-x", Version: "2.1.280"}
}
func (f *fake) Prompt(ctx context.Context, r provider.PromptRequest) (string, error) {
	if s, ok, _ := f.Lookup(ctx, r.SessionID); ok && s.Liveness == provider.Terminal {
		return "", provider.ErrSessionLive
	}
	return "", provider.ErrNotImplemented
}
func (f *fake) Interrupt(context.Context, string) error { return provider.ErrNotImplemented }
func (f *fake) Permission(context.Context, string, string, string) error {
	return provider.ErrNotImplemented
}
func (f *fake) Question(context.Context, string, string, map[string]string) error {
	return provider.ErrNotImplemented
}

type once struct{ done bool }

func (o *once) Poll(context.Context) ([]event.Message, error) {
	if o.done {
		return nil, nil
	}
	o.done = true
	return []event.Message{event.UserPrompt{Text: "hi"}, event.Status{State: event.StateBusy, SessionID: "live", Provider: "claude"}, event.TextDelta{Text: "hello"}}, nil
}

var now = time.Date(2026, 11, 22, 16, 0, 30, 186e6, time.UTC)

// server serves the fake adapters; configure changes the Server before it starts.
func server(t *testing.T, configure ...func(*Server)) (*httptest.Server, *hub.Hub) {
	t.Helper()
	reg := provider.NewRegistry()
	reg.Register(&fake{name: "claude", sessions: []provider.Session{
		{ID: "live", Provider: "claude", Title: "Live one", Cwd: "/w", Updated: now, Status: "busy", Liveness: provider.Terminal, Drive: provider.Drive{Prompt: provider.DriveNone}},
		{ID: "old", Provider: "claude", Title: "Old one", Cwd: "/w", Updated: now.Add(-2 * time.Hour), Status: "idle", Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone}},
	}}, "claude-sync")
	reg.Register(&fake{name: "pi", sessions: []provider.Session{
		{ID: "p1", Provider: "pi", Title: "Pi one", Cwd: "/w", Updated: now.Add(-time.Hour), Status: "idle", Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone}},
	}})
	reg.Plan("codex")
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		a, _, err := reg.Find(ctx, "", id)
		if err != nil {
			return nil, false, nil
		}
		f, err := a.Follow(ctx, id)
		return f, true, err
	}, hub.Options{PollInterval: 10 * time.Millisecond})
	s := &Server{Token: token, Registry: reg, Hub: h, Version: "test", Expose: "off", DefaultProvider: "claude", Heartbeat: 50 * time.Millisecond}
	for _, c := range configure {
		c(s)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); h.Close() })
	return ts, h
}

func do(t *testing.T, ts *httptest.Server, method, path, body string, auth bool) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ts.URL+path, r)
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func expect(t *testing.T, ts *httptest.Server, method, path, body string, code int, want string) {
	t.Helper()
	got, b := do(t, ts, method, path, body, true)
	if got != code || (want != "" && strings.TrimSpace(b) != want) {
		t.Errorf("%s %s: %d %s, want %d %s", method, path, got, b, code, want)
	}
}

func TestAuth(t *testing.T) {
	ts, _ := server(t)
	code, body := do(t, ts, "GET", "/api/info", "", false)
	if code != 401 || body != `{"error":{"code":"auth_failed","message":"Unauthorized"}}` {
		t.Fatalf("no token: %d %s", code, body)
	}
	if code, _ := do(t, ts, "GET", "/api/info?token="+token, "", false); code != 200 {
		t.Fatalf("query token: %d", code)
	}
	if code, _ := do(t, ts, "GET", "/api/nothing", "", false); code != 401 {
		t.Fatalf("unknown route without token: %d", code)
	}
	expect(t, ts, "GET", "/api/nothing", "", 404, `{"error":"Not found"}`)
}

func TestProviderGuard(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "GET", "/api/sessions?provider=bogus", "", 400, `{"error":"Unsupported provider \"bogus\". Supported providers: claude, claude-sync, codex, pi"}`)
	expect(t, ts, "POST", "/api/interrupt", `{"sessionId":"live","provider":"bogus"}`, 400, "")
	expect(t, ts, "GET", "/api/sessions?provider=codex", "", 200, `{"error":"Provider \"codex\" is not installed on this machine","sessions":[]}`)
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi","provider":"codex"}`, 501, `{"error":"Provider \"codex\" is not installed on this machine"}`)
	expect(t, ts, "GET", "/api/info?provider=codex", "", 501, `{"error":{"code":"provider_unsupported","message":"Provider \"codex\" is not installed on this machine"}}`)
	expect(t, ts, "POST", "/api/codex/ensure-app-server", "", 501, "")
	expect(t, ts, "POST", "/api/prompt", `{not json`, 400, `{"error":"Invalid JSON body"}`)
}

func TestSessions(t *testing.T) {
	ts, _ := server(t)
	_, body := do(t, ts, "GET", "/api/sessions", "", true)
	var r struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Sessions) != 3 || r.Sessions[0]["id"] != "live" || r.Sessions[1]["id"] != "p1" || r.Sessions[2]["id"] != "old" {
		t.Fatalf("merge order: %s", body)
	}
	first := r.Sessions[0]
	for k, v := range map[string]any{"title": "Live one", "timestamp": "2026-11-22T16:00:30.186Z", "cwd": "/w", "provider": "claude",
		"status": "busy", "liveness": "terminal", "drive": "none", "canApprove": false} {
		if first[k] != v {
			t.Errorf("%s = %v, want %v", k, first[k], v)
		}
	}
	if _, ok := first["experimental"]; ok {
		t.Errorf("experimental on a Claude session: %v", first)
	}
	_, body = do(t, ts, "GET", "/api/sessions?limit=1&provider=claude-sync", "", true)
	if !strings.Contains(body, `"id":"live"`) || strings.Count(body, `"id"`) != 1 {
		t.Fatalf("limit+alias: %s", body)
	}
}

// S6: the unfiltered list holds the configured providers only; ?provider= still picks any served one.
func TestSessionProviders(t *testing.T) {
	ids := func(ts *httptest.Server, path string) string {
		_, body := do(t, ts, "GET", path, "", true)
		var r struct {
			Sessions []struct{ ID string } `json:"sessions"`
		}
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range r.Sessions {
			out = append(out, s.ID)
		}
		return strings.Join(out, ",")
	}
	ts, _ := server(t, func(s *Server) { s.SessionProviders = []string{"pi"} })
	if got := ids(ts, "/api/sessions"); got != "p1" {
		t.Fatalf("pi only: %s", got)
	}
	if got := ids(ts, "/api/sessions?provider=claude"); got != "live,old" {
		t.Fatalf("filter: %s", got)
	}
	ts, _ = server(t, func(s *Server) { s.SessionProviders = []string{"claude-sync", "pi"} })
	if got := ids(ts, "/api/sessions"); got != "live,p1,old" {
		t.Fatalf("alias and merge: %s", got)
	}
}

func TestStatusAndPrompt(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "GET", "/api/status", "", 400, `{"error":"Missing 'sessionId'"}`)
	expect(t, ts, "GET", "/api/status?sessionId=nope", "", 404, `{"error":"Session not found"}`)
	expect(t, ts, "GET", "/api/status?sessionId=live", "", 200, `{"bashAutoAllow":false,"canApprove":false,"drive":"none","liveness":"terminal","provider":"claude","sessionId":"live","state":"busy"}`)
	// A wrong provider guess still finds the session.
	expect(t, ts, "GET", "/api/status?sessionId=p1&provider=claude", "", 200, `{"bashAutoAllow":false,"canApprove":false,"drive":"none","liveness":"ended","provider":"pi","sessionId":"p1","state":"idle"}`)

	expect(t, ts, "POST", "/api/prompt", `{}`, 400, `{"error":"Missing 'text' field"}`)
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi","sessionId":"live"}`, 409, `{"code":"session_live","error":"Session is running in a terminal and cannot be driven"}`)
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi","sessionId":"live","force":true,"fork":true}`, 409, "")
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi","sessionId":"old"}`, 501, `{"error":"driving not implemented yet"}`)
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi"}`, 501, "")
	expect(t, ts, "POST", "/api/prompt", `{"text":"hi","sessionId":"nope"}`, 404, `{"error":"Session not found"}`)

	expect(t, ts, "POST", "/api/permission-response", `{}`, 400, `{"error":"Missing 'sessionId'"}`)
	expect(t, ts, "POST", "/api/permission-response", `{"sessionId":"nope","decision":"allow"}`, 404, "")
	expect(t, ts, "POST", "/api/permission-response", `{"sessionId":"live","decision":"allow"}`, 501, "")
	expect(t, ts, "POST", "/api/question-response", `{"sessionId":"live","answer":"{\"Q\":\"A\"}"}`, 501, "")
	expect(t, ts, "POST", "/api/interrupt", `{"sessionId":"nope"}`, 404, `{"error":"Session not found"}`)
	expect(t, ts, "POST", "/api/interrupt", `{"sessionId":"live"}`, 501, "")
}

func TestMessagesAndHistory(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "GET", "/api/messages", "", 400, `{"error":"Missing 'sessionId'"}`)
	expect(t, ts, "GET", "/api/messages?sessionId=nope", "", 200, `{"messages":[],"provider":null,"sessionId":"nope","state":"idle"}`)
	_, body := do(t, ts, "GET", "/api/messages?sessionId=live&after=0", "", true)
	want := `{"messages":[{"id":1,"type":"user_prompt","text":"hi"},{"id":2,"type":"status","state":"busy","sessionId":"live","provider":"claude"},{"id":3,"type":"text_delta","text":"hello"}],"provider":"claude","sessionId":"live","state":"busy"}`
	if body != want {
		t.Fatalf("messages:\n%s\nwant\n%s", body, want)
	}
	_, body = do(t, ts, "GET", "/api/messages?sessionId=live&after=2", "", true)
	if !strings.HasPrefix(body, `{"messages":[{"id":3,`) {
		t.Fatalf("after: %s", body)
	}
	expect(t, ts, "GET", "/api/sessions/live/history?limit=50", "", 200, `{"history":[{"role":"user","text":"hi"},{"role":"assistant","text":"hello"}]}`)
	expect(t, ts, "GET", "/api/sessions/nope/history", "", 200, `{"history":[]}`)
	expect(t, ts, "GET", "/api/debug/thread/live", "", 200, `{"provider":"claude","records":[{"type":"user"}],"sessionId":"live"}`)
	expect(t, ts, "GET", "/api/debug/status/nope", "", 404, "")
}

func TestInfoAndMisc(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "GET", "/api/info", "", 200, `{"account":{"email":"user@example.org"},"extra":{"expose":"off"},"model":"claude-x","policy":true,"provider":"claude","server":{"name":"agentd","providers":[`+
		`{"name":"claude","label":"Claude Code","installed":true,"experimental":false,"canFollow":true,"canHost":true,"canDriveTerminal":true,"canApprove":true},`+
		`{"name":"pi","label":"pi","installed":true,"experimental":false,"canFollow":true,"canHost":true,"canDriveTerminal":true,"canApprove":true},`+
		`{"name":"codex","label":"Codex","installed":false,"experimental":true,"canFollow":true,"canHost":true,"canDriveTerminal":true,"canApprove":true}],`+
		`"version":"test"},"version":"2.1.280"}`)
	_, body := do(t, ts, "GET", "/api/update-check", "", true)
	if !strings.Contains(body, `"currentVersion":"test"`) || !strings.Contains(body, `"updateAvailable":null`) {
		t.Fatalf("update-check: %s", body)
	}
	_, body = do(t, ts, "GET", "/api/metrics", "", true)
	if !strings.Contains(body, `"codex":{"subscribedSessions":[]}`) {
		t.Fatalf("metrics: %s", body)
	}
}

// experimental is an adapter written from documentation only (Codex): its sessions and /info say so.
type experimental struct{ *fake }

func (e experimental) Info(ctx context.Context) provider.Info {
	i := e.fake.Info(ctx)
	i.Experimental = true
	return i
}

func TestExperimentalProvider(t *testing.T) {
	ts, _ := server(t, func(s *Server) {
		s.Registry.Register(experimental{&fake{name: "codex", sessions: []provider.Session{{ID: "c1", Provider: "codex", Title: "Codex one",
			Cwd: "/w", Updated: now, Status: "idle", Liveness: provider.Ended, Drive: provider.Drive{Prompt: provider.DriveNone}, Experimental: true}}}})
	})
	_, body := do(t, ts, "GET", "/api/sessions?provider=codex", "", true)
	if !strings.Contains(body, `"id":"c1"`) || !strings.Contains(body, `"experimental":true`) {
		t.Fatalf("sessions: %s", body)
	}
	_, body = do(t, ts, "GET", "/api/info?provider=codex", "", true)
	if !strings.Contains(body, `"experimental":true`) || !strings.Contains(body, `"provider":"codex"`) {
		t.Fatalf("info: %s", body)
	}
	// Served now: server.providers says so, whichever provider /info was asked about.
	_, body = do(t, ts, "GET", "/api/info", "", true)
	if !strings.Contains(body, `{"name":"codex","label":"Codex","installed":true,"experimental":true,`) {
		t.Fatalf("info providers: %s", body)
	}
}

// sse opens /events and returns a line reader.
func sse(t *testing.T, ts *httptest.Server, query string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events?"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	return bufio.NewReader(resp.Body), func() { cancel(); resp.Body.Close() }
}

func readFrame(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var lines []string
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v (%q)", err, lines)
		}
		if l == "\n" {
			return strings.Join(lines, "")
		}
		lines = append(lines, l)
	}
}

func TestEvents(t *testing.T) {
	ts, h := server(t)
	expect(t, ts, "GET", "/api/events", "", 400, `{"error":"Missing 'sessionId' query parameter"}`)

	r, closeFn := sse(t, ts, "sessionId=live&needReplay=true")
	defer closeFn()
	if f := readFrame(t, r); f != ":ok\n" {
		t.Fatalf("first frame %q", f)
	}
	if f := readFrame(t, r); f != "id: 1\ndata: {\"type\":\"user_prompt\",\"text\":\"hi\"}\n" {
		t.Fatalf("replay frame %q", f)
	}
	readFrame(t, r)
	readFrame(t, r)
	h.Publish("live", event.TextDelta{Text: "live!"})
	if f := readFrame(t, r); f != "id: 4\ndata: {\"type\":\"text_delta\",\"text\":\"live!\"}\n" {
		t.Fatalf("live frame %q", f)
	}
	if f := readFrame(t, r); f != ":heartbeat\n" {
		t.Fatalf("heartbeat %q", f)
	}

	// Without needReplay only new messages arrive.
	r2, close2 := sse(t, ts, "sessionId=live")
	defer close2()
	if f := readFrame(t, r2); f != ":ok\n" {
		t.Fatalf("first frame %q", f)
	}
	h.Publish("live", event.TextDelta{Text: "next"})
	if f := readFrame(t, r2); !strings.HasPrefix(f, "id: 5\n") {
		t.Fatalf("no-replay frame %q", f)
	}
}

func TestRedactURL(t *testing.T) {
	u, _ := url.Parse("/api/events?sessionId=a&token=" + token)
	if got := RedactURL(u); strings.Contains(got, token) || !strings.Contains(got, "token=REDACTED") {
		t.Fatal(got)
	}
}
