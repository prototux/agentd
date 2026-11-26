package approval

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsShell(t *testing.T) {
	for _, tc := range []struct {
		provider, tool string
		want           bool
	}{
		{"claude", "Bash", true},
		{"claude", "bash", false}, // case matters: Claude Code's tool is "Bash"
		{"claude", "Read", false},
		{"codex", "shell", true},
		{"codex", "apply_patch", false},
		{"pi", "bash", true},
		{"pi", "write", false},
		{"opencode", "shell", true},
		{"opencode", "bash", true},
		{"opencode", "edit", false},
		{"hermes", "terminal", true},
		{"hermes", "edit", false},
		{"bogus", "Bash", false},
		{"claude", "", false},
	} {
		if got := IsShell(tc.provider, tc.tool); got != tc.want {
			t.Errorf("IsShell(%q, %q) = %v, want %v", tc.provider, tc.tool, got, tc.want)
		}
	}
}

func TestCommand(t *testing.T) {
	if cmd, ok := Command(Request{Input: map[string]any{"command": "ls -la"}}); !ok || cmd != "ls -la" {
		t.Fatalf("%q %v", cmd, ok)
	}
	if _, ok := Command(Request{Input: map[string]any{"path": "/tmp/x"}}); ok {
		t.Fatal("found a command where there was none")
	}
	if _, ok := Command(Request{Input: map[string]any{"command": ""}}); ok {
		t.Fatal("an empty command was found")
	}
	if _, ok := Command(Request{}); ok {
		t.Fatal("found a command in a nil input")
	}
}

// TestPrecedence: session override > provider override > global, each absent level inheriting the
// next. Each case gets a fresh Policy, so no case leaks an override into the next.
func TestPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name string
		// global and provider build the policy; session, set on "override", is the in-memory override
		// (nil: none). query is the session Effective is asked about.
		global           bool
		provider         map[string]bool
		session          *bool
		query, providerQ string
		want             bool
	}{
		{"all off", false, nil, nil, "override", "claude", false},
		{"global on", true, nil, nil, "override", "claude", true},
		{"provider off overrides global on", true, map[string]bool{"claude": false}, nil, "override", "claude", false},
		{"provider on overrides global off", false, map[string]bool{"claude": true}, nil, "override", "claude", true},
		{"a different provider inherits global", true, map[string]bool{"claude": false}, nil, "override", "codex", true},
		{"session on overrides provider off", false, map[string]bool{"claude": false}, ptr(true), "override", "claude", true},
		{"session off overrides provider on", true, map[string]bool{"claude": true}, ptr(false), "override", "claude", false},
		{"a different session inherits provider", false, map[string]bool{"claude": true}, ptr(false), "other", "claude", true},
	} {
		p := NewPolicy("")
		if err := p.Set(tc.global, tc.provider); err != nil {
			t.Fatal(err)
		}
		if tc.session != nil {
			p.SetSession("override", tc.session) // always set on "override", queried on tc.query
		}
		if got := p.Effective(tc.query, tc.providerQ); got != tc.want {
			t.Errorf("%s: Effective(%q, %q) = %v, want %v", tc.name, tc.query, tc.providerQ, got, tc.want)
		}
	}
}

func ptr(b bool) *bool { return &b }

func TestSetSessionClears(t *testing.T) {
	p := NewPolicy("")
	p.SetSession("s", ptr(true))
	if v, ok := p.Session("s"); !ok || !v {
		t.Fatalf("%v %v", v, ok)
	}
	p.SetSession("s", nil)
	if _, ok := p.Session("s"); ok {
		t.Fatal("still set after clearing")
	}
}

// TestStillAsk: positives (still reaches the phone even with the policy on) and negatives (a command
// close enough to look alike, but not one of the listed accidents).
func TestStillAsk(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{"sudo apt update", true},
		{"echo hi && sudo reboot", true},
		{"rm -rf /tmp/build", true},
		{"rm -fr /tmp/build", true},
		{"rm -r -f /tmp/build", true},
		{"rm -Rf /tmp/build", true},
		{"rm --recursive --force /tmp/build", true},
		{"rm -rfv /tmp/build", true},
		{"bash -c 'rm -rf /tmp/build'", true},
		{"env X=1 rm -rf /tmp/build", true},
		{"echo hi; rm -rf /tmp/build", true},
		{"echo hi | xargs rm -rf", true},
		{"git push -f origin main", true},
		{"git push --force origin main", true},
		{"git push --force-with-lease origin main", true},
		{"git push origin +main:main", true},
		{"git reset --hard HEAD~1", true},
		{"git clean -f", true},
		{"git clean -fd", true},
		{"git clean --force", true},
		{"dd if=/dev/zero of=/dev/sda", true},
		{"mkfs /dev/sda1", true},
		{"mkfs.ext4 /dev/sda1", true},

		{"rm -r dir", false},  // recursive alone: routine
		{"rm -f file", false}, // force alone: routine
		{"rm file", false},
		{"git push origin main", false}, // no force
		{"git reset --soft HEAD~1", false},
		{"git reset --mixed HEAD~1", false},
		{"git clean -n", false}, // dry run, no force
		{"git status", false},
		{"ddrescue /dev/sda /dev/sdb", false}, // "dd" is not a word in "ddrescue"
		{"npm add left-pad", false},           // nor in "add"
		{"ls -la", false},
		{"", false},
	} {
		if got := stillAskMatch(tc.cmd); got != tc.want {
			t.Errorf("stillAskMatch(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestStillAskLabels(t *testing.T) {
	labels := StillAskLabels()
	want := []string{"sudo", "rm -rf", "git push --force", "git reset --hard", "git clean -f", "dd", "mkfs"}
	if len(labels) != len(want) {
		t.Fatalf("%v", labels)
	}
	for i, w := range want {
		if labels[i] != w {
			t.Errorf("label %d = %q, want %q", i, labels[i], w)
		}
	}
}

func TestAutoAllow(t *testing.T) {
	p := NewPolicy("")
	if err := p.Set(true, nil); err != nil {
		t.Fatal(err)
	}
	allow := Request{SessionID: "s", Provider: "claude", Kind: Permission, ToolName: "Bash", Input: map[string]any{"command": "ls -la"}}
	if !p.AutoAllow(allow) {
		t.Fatal("not auto-allowed")
	}
	if p.AutoAllow(Request{SessionID: "s", Provider: "claude", Kind: Question, ToolName: "Bash", Input: allow.Input}) {
		t.Fatal("a question was auto-allowed")
	}
	if p.AutoAllow(Request{SessionID: "s", Provider: "claude", Kind: Permission, ToolName: "Read", Input: map[string]any{"path": "/x"}}) {
		t.Fatal("a non-shell tool was auto-allowed")
	}
	if p.AutoAllow(Request{SessionID: "s", Provider: "claude", Kind: Permission, ToolName: "Bash", Input: map[string]any{}}) {
		t.Fatal("a request without a command was auto-allowed")
	}
	stillAsked := Request{SessionID: "s", Provider: "claude", Kind: Permission, ToolName: "Bash", Input: map[string]any{"command": "rm -rf /"}}
	if p.AutoAllow(stillAsked) {
		t.Fatal("a still-ask command was auto-allowed")
	}
	if err := p.Set(false, nil); err != nil {
		t.Fatal(err)
	}
	if p.AutoAllow(allow) {
		t.Fatal("auto-allowed with the policy off")
	}
	// A nil *Policy (the feature off entirely) is never asked to decide.
	var nilPolicy *Policy
	if nilPolicy.AutoAllow(allow) {
		t.Fatal("a nil policy auto-allowed")
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "policy.json")
	p := NewPolicy(path)
	if err := p.Load(); err != nil { // missing file: all off, no error
		t.Fatal(err)
	}
	if g, provs := p.Snapshot(); g || len(provs) != 0 {
		t.Fatalf("missing file not all off: %v %v", g, provs)
	}
	if err := p.Set(true, map[string]bool{"claude": true, "codex": false}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	q := NewPolicy(path)
	if err := q.Load(); err != nil {
		t.Fatal(err)
	}
	g, provs := q.Snapshot()
	if !g || !provs["claude"] || provs["codex"] {
		t.Fatalf("round trip: %v %v", g, provs)
	}
	// A session override never persists.
	p.SetSession("s", ptr(true))
	r := NewPolicy(path)
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Session("s"); ok {
		t.Fatal("a session override persisted")
	}
}

func TestCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewPolicy(path)
	if err := p.Load(); err == nil {
		t.Fatal("corrupt file not reported")
	}
	// The caller logs the error and leaves the policy as constructed: all off.
	if g, provs := p.Snapshot(); g || len(provs) != 0 {
		t.Fatalf("corrupt file left something on: %v %v", g, provs)
	}
}
