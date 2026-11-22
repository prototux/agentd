package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A configuration error exits 2, which the systemd unit does not restart: otherwise a bad
// AGENTD_SESSION_PROVIDERS or a missing token restarts every 5 s forever and the unit never fails.
func TestConfigErrorsDoNotRestartTheService(t *testing.T) {
	unit, err := os.ReadFile(filepath.Join("..", "..", "contrib", "agentd.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "\nRestartPreventExitStatus=2\n") {
		t.Fatal("agentd.service restarts on exit status 2")
	}

	home := t.TempDir() // build writes the hook secret and the pi extension under HOME
	t.Setenv("HOME", home)
	t.Setenv("BRIDGE_TOKEN", "")
	t.Setenv("AGENTD_SESSION_PROVIDERS", "")
	noToken := filepath.Join(home, "none.json")
	withToken := filepath.Join(home, "config.json")
	os.WriteFile(noToken, []byte(`{}`), 0o600)
	os.WriteFile(withToken, []byte(`{"token":"test-token"}`), 0o600)
	for name, args := range map[string][]string{
		"missing token":          {"--config", noToken, "--loopback"},
		"planned provider":       {"--config", withToken, "--loopback", "--session-providers", "claude,codex"},
		"unknown provider (env)": {"--config", withToken, "--loopback"},
	} {
		if name == "unknown provider (env)" {
			t.Setenv("AGENTD_SESSION_PROVIDERS", "bogus")
		}
		if code := serve(args, io.Discard); code != 2 {
			t.Errorf("%s: exit %d, want 2", name, code)
		}
		t.Setenv("AGENTD_SESSION_PROVIDERS", "")
	}
}
