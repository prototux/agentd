package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/prototux/agentd/internal/approval"
)

func TestPolicyAuth(t *testing.T) {
	ts, _ := server(t)
	if code, _ := do(t, ts, "GET", "/api/policy", "", false); code != 401 {
		t.Fatalf("GET without a token: %d", code)
	}
	if code, _ := do(t, ts, "PUT", "/api/policy", `{"bashAutoAllow":{"global":true}}`, false); code != 401 {
		t.Fatalf("PUT without a token: %d", code)
	}
	if code, _ := do(t, ts, "POST", "/api/sessions/live/policy", `{"bashAutoAllow":true}`, false); code != 401 {
		t.Fatalf("session POST without a token: %d", code)
	}
}

func TestPolicyGetDefault(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "GET", "/api/policy", "", 200,
		`{"bashAutoAllow":{"global":false,"providers":{}},"stillAsk":["sudo","rm -rf","git push --force","git reset --hard","git clean -f","dd","mkfs"]}`)
}

func TestPolicyPut(t *testing.T) {
	p := approval.NewPolicy("")
	ts, _ := server(t, func(s *Server) { s.Policy = p })
	expect(t, ts, "PUT", "/api/policy", `{"bashAutoAllow":{"global":true,"providers":{"codex":false}}}`, 200,
		`{"bashAutoAllow":{"global":true,"providers":{"codex":false}},"stillAsk":["sudo","rm -rf","git push --force","git reset --hard","git clean -f","dd","mkfs"]}`)
	if g, provs := p.Snapshot(); !g || provs["codex"] {
		t.Fatalf("not applied to the server's policy: %v %v", g, provs)
	}
	// Replaces: a second PUT with providers missing clears the earlier override (inherits global again).
	expect(t, ts, "PUT", "/api/policy", `{"bashAutoAllow":{"global":false}}`, 200,
		`{"bashAutoAllow":{"global":false,"providers":{}},"stillAsk":["sudo","rm -rf","git push --force","git reset --hard","git clean -f","dd","mkfs"]}`)

	expect(t, ts, "PUT", "/api/policy", `{"bashAutoAllow":{"global":true,"providers":{"bogus":true}}}`, 400,
		`{"code":"unknown_provider","error":"Unknown provider \"bogus\" in bashAutoAllow.providers"}`)
	expect(t, ts, "PUT", "/api/policy", `{}`, 400, `{"error":"Missing 'bashAutoAllow'"}`)
	expect(t, ts, "PUT", "/api/policy", `{"bashAutoAllow":{"providers":{"claude":"yes"}}}`, 400,
		`{"error":"bashAutoAllow.providers.claude must be true or false"}`)
}

func TestSessionPolicy(t *testing.T) {
	ts, _ := server(t)
	expect(t, ts, "POST", "/api/sessions/nope/policy", `{"bashAutoAllow":true}`, 404, `{"error":"Session not found"}`)
	expect(t, ts, "POST", "/api/sessions/live/policy", `{}`, 400, `{"error":"Missing 'bashAutoAllow'"}`)
	expect(t, ts, "POST", "/api/sessions/live/policy", `{"bashAutoAllow":"maybe"}`, 400, `{"error":"'bashAutoAllow' must be true, false or null"}`)

	// Set on: the session overrides the (off) global switch.
	expect(t, ts, "POST", "/api/sessions/live/policy", `{"bashAutoAllow":true}`, 200,
		`{"bashAutoAllow":{"effective":true,"session":true}}`)
	// Reflected on /sessions and /status.
	_, body := do(t, ts, "GET", "/api/status?sessionId=live", "", true)
	if !strings.Contains(body, `"bashAutoAllow":true`) || !strings.Contains(body, `"bashAutoAllowSession":true`) {
		t.Fatalf("status: %s", body)
	}
	_, body = do(t, ts, "GET", "/api/sessions?provider=claude", "", true)
	var r struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	if r.Sessions[0]["bashAutoAllow"] != true || r.Sessions[0]["bashAutoAllowSession"] != true {
		t.Fatalf("sessions: %v", r.Sessions[0])
	}
	// A session without an override carries no bashAutoAllowSession field at all.
	if _, ok := r.Sessions[1]["bashAutoAllowSession"]; ok {
		t.Fatalf("unset override present: %v", r.Sessions[1])
	}

	// Clear: back to the global switch, and the field disappears again.
	expect(t, ts, "POST", "/api/sessions/live/policy", `{"bashAutoAllow":null}`, 200,
		`{"bashAutoAllow":{"effective":false,"session":null}}`)
	_, body = do(t, ts, "GET", "/api/status?sessionId=live", "", true)
	if strings.Contains(body, "bashAutoAllowSession") {
		t.Fatalf("status still carries the cleared override: %s", body)
	}
}

// PUT /api/policy needs CORS preflight to allow the PUT method too (api.go's cors middleware).
func TestPolicyCORSPreflightIncludesPUT(t *testing.T) {
	ts, _ := server(t, func(s *Server) { s.AllowCORS = true })
	req, _ := http.NewRequest("OPTIONS", ts.URL+"/api/policy", nil)
	req.Header.Set("Origin", "http://example.org")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || !strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "PUT") {
		t.Fatalf("preflight: %d %q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Methods"))
	}
}
