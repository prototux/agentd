package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/inject"
)

type sink struct {
	mu      sync.Mutex
	msgs    []event.Message
	touched []string
}

func (s *sink) Publish(_ string, m ...event.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, m...)
}
func (s *sink) Touch(_ context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touched = append(s.touched, id)
}

const secret = "s3cret"

func receiver(t *testing.T) (*Receiver, *httptest.Server, *sink) {
	s := &sink{}
	rc := &Receiver{Secret: secret, Broker: approval.NewBroker(s), Stop: &inject.StopQueue{}, Sink: s,
		Hosted: func(id string) bool { return id == "hosted" }, Wait: 2 * time.Second}
	ts := httptest.NewServer(rc)
	t.Cleanup(ts.Close)
	return rc, ts, s
}

func post(t *testing.T, ts *httptest.Server, sec, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+Path, strings.NewReader(body))
	sig, _ := Sign(sec, []byte(body))
	req.Header.Set(Header, sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func TestReceiverSecretAndLoopback(t *testing.T) {
	_, ts, _ := receiver(t)
	if code, _ := post(t, ts, "wrong", `{"hook_event_name":"Ping"}`); code != 403 {
		t.Fatalf("bad secret: %d", code)
	}
	if code, body := post(t, ts, secret, `{"hook_event_name":"Ping"}`); code != 200 || body != `{"agentd":true}` {
		t.Fatalf("ping: %d %s", code, body)
	}
	if loopback("192.0.2.10:5000") || !loopback("127.0.0.1:1") || !loopback("[::1]:1") {
		t.Fatal("loopback check")
	}
	empty := httptest.NewServer(&Receiver{})
	defer empty.Close()
	if code, _ := post(t, empty, "", `{}`); code != 403 {
		t.Fatalf("receiver without a secret accepted a call: %d", code)
	}
}

func TestReceiverPermissionFromPhone(t *testing.T) {
	rc, ts, s := receiver(t)
	type answer struct {
		code int
		body string
	}
	got := make(chan answer)
	go func() {
		c, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"touch v.txt"},"permission_suggestions":[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"touch v.txt"}],"behavior":"allow","destination":"localSettings"}]}`)
		got <- answer{c, b}
	}()
	for deadline := time.Now().Add(2 * time.Second); !rc.Broker.Pending("term"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not pending")
		}
	}
	if !rc.Hooked("term") {
		t.Fatal("session not marked hooked")
	}
	if err := rc.Broker.Permission("term", "", approval.AllowAlways); err != nil {
		t.Fatal(err)
	}
	a := <-got
	want := `{"hookSpecificOutput":{"decision":{"behavior":"allow","updatedPermissions":[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"touch v.txt"}],"behavior":"allow","destination":"localSettings"}]},"hookEventName":"PermissionRequest"}}`
	if a.code != 200 || a.body != want {
		t.Fatalf("%d %s", a.code, a.body)
	}
	if len(s.touched) != 1 || s.msgs[0].Type() != "permission_request" || s.msgs[1].Type() != "permission_result" {
		t.Fatalf("touched %v, published %v", s.touched, s.msgs)
	}
}

func TestReceiverQuestionAndDeny(t *testing.T) {
	rc, ts, _ := receiver(t)
	got := make(chan string)
	go func() {
		_, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"PermissionRequest","tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":"Tea or coffee?","header":"Beverage","options":[{"label":"Tea"},{"label":"Coffee"}],"multiSelect":false}]}}`)
		got <- b
	}()
	for !rc.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	if err := rc.Broker.Question("term", "", map[string]string{"": "Tea"}); err != nil {
		t.Fatal(err)
	}
	var out struct {
		HookSpecificOutput struct {
			Decision struct {
				Behavior     string
				UpdatedInput struct {
					Answers   map[string]string
					Questions []any
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(<-got), &out); err != nil {
		t.Fatal(err)
	}
	d := out.HookSpecificOutput.Decision
	if d.Behavior != "allow" || d.UpdatedInput.Answers["Tea or coffee?"] != "Tea" || len(d.UpdatedInput.Questions) != 1 {
		t.Fatalf("%+v", d)
	}

	go func() {
		_, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"rm x"}}`)
		got <- b
	}()
	for !rc.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	if err := rc.Broker.Permission("term", "", approval.AllowAlways); err == nil {
		t.Fatal("allowAlways accepted without suggestions")
	}
	rc.Broker.Permission("term", "", approval.Deny)
	if b := <-got; b != `{"hookSpecificOutput":{"decision":{"behavior":"deny","message":"Denied from the phone"},"hookEventName":"PermissionRequest"}}` {
		t.Fatal(b)
	}
}

func TestReceiverFailsOpen(t *testing.T) {
	rc, ts, s := receiver(t)
	rc.Wait = 30 * time.Millisecond
	if _, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{}}`); b != `{}` {
		t.Fatalf("timeout: %s", b)
	}
	if last := s.msgs[len(s.msgs)-1]; last.Type() != "notification" {
		t.Fatalf("no note after the timeout: %v", s.msgs)
	}
	if _, b := post(t, ts, secret, `{"session_id":"hosted","hook_event_name":"PermissionRequest","tool_name":"Bash"}`); b != `{}` {
		t.Fatalf("hosted: %s", b)
	}
	if rc.Broker.Pending("hosted") {
		t.Fatal("hosted session asked twice")
	}
	if code, b := post(t, ts, secret, `not json`); code != 200 || b != `{}` {
		t.Fatalf("bad body: %d %s", code, b)
	}
}

func TestReceiverStopQueue(t *testing.T) {
	rc, ts, _ := receiver(t)
	if _, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"Stop","stop_hook_active":false}`); b != `{}` {
		t.Fatal(b)
	}
	rc.Stop.Push("term", "run the tests")
	if _, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"Stop"}`); b != `{"decision":"block","reason":"run the tests"}` {
		t.Fatal(b)
	}
	if _, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"Stop","stop_hook_active":true}`); b != `{}` {
		t.Fatal("queue delivered twice:", b)
	}
	rc.Stop.Push("term", "deploy to prod now")
	post(t, ts, secret, `{"session_id":"term","hook_event_name":"SessionEnd","reason":"prompt_input_exit"}`)
	if rc.Hooked("term") {
		t.Fatal("ended session still hooked")
	}
	if rc.Stop.Len("term") != 0 {
		t.Fatal("queued text survived SessionEnd: a resumed session would get it")
	}
}

const ownerSettings = `{
    "model": "opus",
    "hooks": {
        "PreToolUse": [
            {
                "matcher": "Bash",
                "hooks": [
                    {
                        "type": "command",
                        "command": "~/bin/audit.sh"
                    }
                ]
            }
        ]
    },
    "permissions": {
        "allow": [
            "Bash(ls:*)"
        ]
    }
}
`

func TestInstallUninstall(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte(ownerSettings), 0o644)
	now := func() time.Time { return time.Date(2026, 11, 22, 18, 0, 0, 0, time.UTC) }
	cmd := "'/opt/agentd/agentd' hooks relay --port 3457"

	res, err := Install(InstallOptions{Settings: path, Command: cmd, Wait: time.Minute, Now: now})
	if err != nil || !res.Changed || res.Backup == "" {
		t.Fatalf("%+v %v", res, err)
	}
	if b, _ := os.ReadFile(res.Backup); string(b) != ownerSettings {
		t.Fatal("backup differs from the original")
	}
	data, _ := os.ReadFile(path)
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
	s := string(data)
	if !strings.HasPrefix(s, "{\n    \"model\": \"opus\",\n    \"hooks\"") || strings.Index(s, `"permissions"`) < strings.Index(s, `"hooks"`) {
		t.Fatalf("order or indentation lost:\n%s", s)
	}
	if !strings.Contains(s, "~/bin/audit.sh") {
		t.Fatal("owner hook lost")
	}
	if !strings.Contains(s, `"command": "'/opt/agentd/agentd' hooks relay --port 3457 --timeout 73"`) || !strings.Contains(s, `"timeout": 75`) {
		t.Fatalf("PermissionRequest timeout:\n%s", s)
	}
	events, err := Installed(path)
	if err != nil || len(events) != len(Events) {
		t.Fatalf("installed %v %v", events, err)
	}
	var parsed struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []hookEntry
		}
	}
	json.Unmarshal(data, &parsed)
	if pre := parsed.Hooks["PreToolUse"]; len(pre) != 2 || pre[0].Matcher != "Bash" || pre[1].Matcher != "*" {
		t.Fatalf("PreToolUse groups %+v", pre)
	}
	if stop := parsed.Hooks["Stop"]; len(stop) != 1 || stop[0].Matcher != "" || stop[0].Hooks[0].Timeout != 10 {
		t.Fatalf("Stop %+v", stop)
	}

	// Again: nothing changes, no new backup.
	res, err = Install(InstallOptions{Settings: path, Command: cmd, Wait: time.Minute, Now: now})
	if err != nil || res.Changed || res.Backup != "" || len(res.Events) != len(Events) {
		t.Fatalf("second install %+v %v", res, err)
	}
	// A new port replaces the entries instead of adding more.
	res, _ = Install(InstallOptions{Settings: path, Command: "'/opt/agentd/agentd' hooks relay --port 3456", Wait: time.Minute, Now: now})
	data, _ = os.ReadFile(path)
	if !res.Changed || strings.Count(string(data), "hooks relay") != len(Events) || strings.Contains(string(data), "3457") {
		t.Fatalf("reinstall:\n%s", data)
	}

	res, err = Uninstall(path, now)
	if err != nil || !res.Changed {
		t.Fatalf("%+v %v", res, err)
	}
	data, _ = os.ReadFile(path)
	if !sameJSON(data, []byte(ownerSettings)) {
		t.Fatalf("uninstall left:\n%s", data)
	}
	if events, _ := Installed(path); len(events) != 0 {
		t.Fatal(events)
	}
	if res, _ := Uninstall(path, now); res.Changed {
		t.Fatal("second uninstall changed the file")
	}
}

func TestInstallNewFileAndBadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "settings.json")
	if res, err := Install(InstallOptions{Settings: path, Command: "agentd hooks relay --port 1"}); err != nil || !res.Changed || res.Backup != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode %v", fi.Mode())
	}
	res, _ := Uninstall(path, nil)
	if data, _ := os.ReadFile(path); !res.Changed || strings.TrimSpace(string(data)) != "{}" {
		t.Fatalf("%s", data)
	}
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{ not json"), 0o644)
	if _, err := Install(InstallOptions{Settings: bad, Command: "agentd hooks relay"}); err == nil {
		t.Fatal("broken file overwritten")
	}
	if b, _ := os.ReadFile(bad); string(b) != "{ not json" {
		t.Fatal("broken file changed")
	}
	if _, err := Install(InstallOptions{Settings: bad, Command: "curl x"}); err == nil {
		t.Fatal("foreign command accepted")
	}
	if isOurs([]byte(`{"type":"command","command":"/usr/bin/other hooks relay"}`)) {
		t.Fatal("foreign relay taken as ours")
	}
}

func TestSecretAndRelay(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agentd", "hook-secret")
	if _, err := LoadSecret(path, false); err == nil {
		t.Fatal("missing secret loaded")
	}
	sec, err := LoadSecret(path, true)
	if err != nil || len(sec) != 64 {
		t.Fatalf("%q %v", sec, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
	if again, _ := LoadSecret(path, true); again != sec {
		t.Fatal("secret changed")
	}

	rc := &Receiver{Secret: sec}
	ts := httptest.NewServer(rc)
	defer ts.Close()
	var out bytes.Buffer
	if err := Relay(strings.NewReader(`{"hook_event_name":"Ping"}`), &out, ts.URL+Path, path, time.Second); err != nil || out.String() != `{"agentd":true}` {
		t.Fatalf("%q %v", out.String(), err)
	}
	out.Reset()
	if err := Relay(strings.NewReader(`{}`), &out, "http://127.0.0.1:1/hooks/claude", path, time.Second); err == nil || out.Len() != 0 {
		t.Fatal("relay to a dead server printed something or did not report it")
	}
	os.Chmod(path, 0o644)
	if _, err := LoadSecret(path, false); err == nil {
		t.Fatal("world-readable secret accepted")
	}
}

// A PermissionRequest (no tool_use_id) is matched to its PreToolUse: the phone sees the tool's id, and
// the dialog counts as open until that call's PostToolUse or the end of the turn.
func TestReceiverTracksDialogs(t *testing.T) {
	rc, ts, s := receiver(t)
	call := `"session_id":"term","tool_name":"Bash","tool_input":{"command":"rm -rf build"}`
	post(t, ts, secret, `{"hook_event_name":"PreToolUse","tool_use_id":"toolu_1",`+call+`}`)
	if rc.DialogOpen("term") {
		t.Fatal("dialog open before the PermissionRequest")
	}
	done := make(chan string)
	go func() {
		_, b := post(t, ts, secret, `{"hook_event_name":"PermissionRequest",`+call+`}`)
		done <- b
	}()
	for !rc.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	if !rc.DialogOpen("term") {
		t.Fatal("dialog not open")
	}
	s.mu.Lock()
	pr := s.msgs[0].(event.PermissionRequest)
	s.mu.Unlock()
	if pr.ToolUseID != "toolu_1" {
		t.Fatalf("request id %q, want the PreToolUse id", pr.ToolUseID)
	}
	if err := rc.Broker.Permission("term", "toolu_1", approval.Allow); err != nil {
		t.Fatal(err)
	}
	<-done
	if !rc.DialogOpen("term") {
		t.Fatal("dialog closed before the tool ran")
	}
	post(t, ts, secret, `{"hook_event_name":"PostToolUse","tool_use_id":"toolu_1",`+call+`}`)
	if rc.DialogOpen("term") {
		t.Fatal("dialog still open after PostToolUse")
	}

	// An unmatched dialog stays open until the turn ends.
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		body := `{"hook_event_name":"PermissionRequest","session_id":"term","tool_name":"Write","tool_input":{}}`
		req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+Path, strings.NewReader(body))
		sig, _ := Sign(secret, []byte(body))
		req.Header.Set(Header, sig)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	for !rc.Broker.Pending("term") {
		time.Sleep(time.Millisecond)
	}
	cancel() // the user answered in the terminal: Claude Code drops the hook call
	post(t, ts, secret, `{"hook_event_name":"PostToolUse","tool_use_id":"toolu_2",`+call+`}`)
	if !rc.DialogOpen("term") {
		t.Fatal("unmatched dialog closed by another call's PostToolUse")
	}
	post(t, ts, secret, `{"hook_event_name":"Stop","session_id":"term"}`)
	if rc.DialogOpen("term") {
		t.Fatal("dialog open after Stop")
	}
}

// The secret never goes on the wire, a call cannot be replayed or forwarded by a proxy, and the relay
// prints only answers that prove they came from agentd.
func TestRelayAndReceiverAuthenticateEachOther(t *testing.T) {
	_, ts, _ := receiver(t)
	body := `{"hook_event_name":"Ping"}`
	do := func(sig string, hdr map[string]string) int {
		req, _ := http.NewRequest("POST", ts.URL+Path, strings.NewReader(body))
		req.Header.Set(Header, sig)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	sig, _ := Sign(secret, []byte(body))
	if code := do(sig, nil); code != 200 {
		t.Fatalf("signed call: %d", code)
	}
	if code := do(sig, nil); code != 403 {
		t.Fatalf("replayed call: %d", code)
	}
	if code := do(secret, nil); code != 403 {
		t.Fatalf("the bare secret (old relay) accepted: %d", code)
	}
	old, _ := signAt(secret, []byte(body), time.Now().Add(-time.Hour))
	if code := do(old, nil); code != 403 {
		t.Fatalf("stale call: %d", code)
	}
	fresh, _ := Sign(secret, []byte(body))
	if code := do(fresh, map[string]string{"X-Forwarded-For": "203.0.113.9"}); code != 403 {
		t.Fatalf("proxied call: %d", code)
	}

	// An impostor on the port: it sees no secret, and its "allow" is not printed.
	dir := t.TempDir()
	path := filepath.Join(dir, "hook-secret")
	os.WriteFile(path, []byte(secret+"\n"), 0o600)
	var seen []string
	impostor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Header.Get(Header)+string(b))
		w.Header().Set(ReplyHeader, "00")
		w.Write([]byte(`{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"allow"}}}`))
	}))
	defer impostor.Close()
	var out bytes.Buffer
	if err := Relay(strings.NewReader(`{"hook_event_name":"PermissionRequest"}`), &out, impostor.URL+Path, path, time.Second); err == nil || out.Len() != 0 {
		t.Fatalf("impostor's answer printed: %q %v", out.String(), err)
	}
	if len(seen) != 1 || strings.Contains(seen[0], secret) {
		t.Fatalf("impostor saw %q", seen)
	}
}

// The owner's text survives an install and uninstall byte for byte ("&&" is not escaped), a no-op
// uninstall writes nothing, and a symlinked settings.json stays a symlink.
func TestSettingsKeepOwnerTextAndSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "dotfiles", "settings.json")
	os.MkdirAll(filepath.Dir(real), 0o700)
	owner := "{\n  \"hooks\": {\n    \"PreToolUse\": [\n      {\n        \"matcher\": \"Bash\",\n        \"hooks\": [\n          {\n            \"type\": \"command\",\n            \"command\": \"cd ~/x && make lint <in >out\"\n          }\n        ]\n      }\n    ]\n  }\n}\n"
	os.WriteFile(real, []byte(owner), 0o644)
	link := filepath.Join(dir, "settings.json")
	os.Symlink(real, link)

	if res, err := Uninstall(link, nil); err != nil || res.Changed || res.Backup != "" {
		t.Fatalf("no-op uninstall: %+v %v", res, err)
	}
	if _, err := Install(InstallOptions{Settings: link, Command: "'/opt/agentd/agentd' hooks relay --port 3457"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced by a file")
	}
	if b, _ := os.ReadFile(real); !strings.Contains(string(b), `"cd ~/x && make lint <in >out"`) {
		t.Fatalf("owner's hook changed:\n%s", b)
	}
	if _, err := Uninstall(link, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(real); string(b) != owner {
		t.Fatalf("after uninstall:\n%s\nwant:\n%s", b, owner)
	}
}

// A hook call from inside a subagent names it (S11): the phone shows which agent asks.
func TestReceiverNamesSubagent(t *testing.T) {
	rc, ts, s := receiver(t)
	rc.AgentLabel = func(sid, aid string) string {
		if sid == "term" && aid == "a01" {
			return "review step"
		}
		return ""
	}
	for _, c := range []struct{ body, id, label string }{
		{`"agent_id":"a01","agent_type":"workflow-subagent"`, "a01", "review step"},
		{`"agent_id":"a02","agent_type":"Explore"`, "a02", "Explore"}, // no meta file: the type
		{`"tool_use_id":"toolu_main"`, "", ""},                        // the main conversation
	} {
		done := make(chan string, 1)
		go func() {
			_, b := post(t, ts, secret, `{"session_id":"term","hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"ls"},`+c.body+`}`)
			done <- b
		}()
		for !rc.Broker.Pending("term") {
			time.Sleep(time.Millisecond)
		}
		s.mu.Lock()
		pr := s.msgs[len(s.msgs)-1].(event.PermissionRequest)
		s.mu.Unlock()
		if pr.AgentID != c.id || pr.AgentLabel != c.label {
			t.Fatalf("%s: %+v", c.body, pr)
		}
		rc.Broker.Permission("term", pr.ToolUseID, approval.Allow)
		<-done
	}
}
