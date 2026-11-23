package provider

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProviders(t *testing.T) {
	r := registry()
	r.Register(stub{name: "pi", ids: nil}) // registered twice: listed once
	r.Register(stub{name: "other"})
	r.Plan("hermes")
	got := r.Providers()
	var names []string
	for _, d := range got {
		names = append(names, d.Name)
	}
	// Known order first (opencode is neither served nor planned: absent), then the rest; no alias.
	if want := "claude pi codex hermes other"; strings.Join(names, " ") != want {
		t.Fatalf("names = %q, want %q", strings.Join(names, " "), want)
	}
	want := []Descriptor{
		{Name: "claude", Label: "Claude Code", Installed: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
		{Name: "pi", Label: "pi", Installed: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
		{Name: "codex", Label: "Codex", Experimental: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
		{Name: "hermes", Label: "Hermes Agent", Experimental: true, CanFollow: true, CanHost: true, CanDriveTerminal: true, CanApprove: true},
		{Name: "other", Label: "other", Installed: true},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s = %+v, want %+v", want[i].Name, got[i], want[i])
		}
	}
	// A planned name that gets served later is installed, once.
	r.Register(stub{name: "codex"})
	if d := r.Providers()[2]; d.Name != "codex" || !d.Installed || len(r.Providers()) != 5 {
		t.Fatalf("codex served: %+v", r.Providers())
	}
}

func TestDescriptorJSON(t *testing.T) {
	b, _ := json.Marshal(Known[2])
	want := `{"name":"codex","label":"Codex","installed":false,"experimental":true,"canFollow":true,"canHost":true,"canDriveTerminal":true,"canApprove":true}`
	if string(b) != want {
		t.Fatalf("json:\n%s\nwant\n%s", b, want)
	}
}
