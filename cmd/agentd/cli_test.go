package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/prototux/agentd/internal/hooks"
	"github.com/prototux/agentd/internal/procscan"
)

func itoa(i int) string { return strconv.Itoa(i) }

func procStart(t *testing.T, pid int) string {
	t.Helper()
	s, ok := procscan.Default.StartTime(pid)
	if !ok {
		t.Skip("no /proc")
	}
	return s
}

func TestHooksCommandAgainstTempSettings(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, "settings.json")
	secret := filepath.Join(dir, "agentd", "hook-secret")
	os.WriteFile(settings, []byte(`{"theme":"dark"}`), 0o644)
	args := []string{"--settings", settings, "--secret-file", secret, "--port", "3457", "--config", filepath.Join(dir, "none.json")}
	var out, errb bytes.Buffer
	if code := hooksCmd(append([]string{"install"}, args...), nil, &out, &errb); code != 0 {
		t.Fatalf("install: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "hooks installed (backup: ") {
		t.Fatalf("%s", out.String())
	}
	data, _ := os.ReadFile(settings)
	if !strings.Contains(string(data), "hooks relay --port 3457 --secret-file "+secret) || !strings.Contains(string(data), `"theme": "dark"`) {
		t.Fatalf("%s", data)
	}
	if events, _ := hooks.Installed(settings); len(events) != len(hooks.Events) {
		t.Fatal(events)
	}
	if fi, err := os.Stat(secret); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret %v %v", fi, err)
	}
	out.Reset()
	hooksCmd(append([]string{"status"}, args...), nil, &out, &errb)
	if !strings.Contains(out.String(), "SessionStart") || !strings.Contains(out.String(), "not reachable") {
		t.Fatalf("status: %s", out.String())
	}
	out.Reset()
	if code := hooksCmd(append([]string{"uninstall"}, args...), nil, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	data, _ = os.ReadFile(settings)
	if strings.TrimSpace(string(data)) != "{\n  \"theme\": \"dark\"\n}" {
		t.Fatalf("%q", data)
	}

	// The relay never fails the hook, even with agentd down.
	out.Reset()
	if code := hooksCmd(append([]string{"relay"}, args...), strings.NewReader(`{}`), &out, &errb); code != 0 || out.Len() != 0 {
		t.Fatalf("relay: %d %q", code, out.String())
	}
}

func TestWrapperArgs(t *testing.T) {
	got := newSessionArgs("agentd-claude-abc", "/w d", "/usr/bin/claude", []string{"--resume", "x y", "-p"})
	want := "new-session -d -s agentd-claude-abc -c /w d /usr/bin/claude --resume x y -p"
	if strings.Join(got, " ") != want || len(got) != 10 {
		t.Fatalf("%q", got)
	}
	for in, want := range map[string]string{"/usr/bin/agentd": "/usr/bin/agentd", "/a b/agentd": "'/a b/agentd'", "it's": `'it'\''s'`} {
		if got := shellQuote(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
