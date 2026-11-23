package main

import (
	"reflect"
	"testing"

	"github.com/prototux/agentd/internal/claude"
	"github.com/prototux/agentd/internal/codex"
	"github.com/prototux/agentd/internal/hermes"
	"github.com/prototux/agentd/internal/opencode"
	"github.com/prototux/agentd/internal/pi"
	"github.com/prototux/agentd/internal/provider"
)

func TestServedProviders(t *testing.T) {
	reg := provider.NewRegistry()
	reg.Register(claude.New(claude.Options{Home: t.TempDir()}), "claude-sync")
	reg.Register(pi.New(pi.Options{Dir: t.TempDir()}))
	reg.Plan("codex", "opencode", "hermes")
	got, err := servedProviders(reg, []string{"claude-sync", "pi", "claude"}, false)
	if err != nil || !reflect.DeepEqual(got, []string{"claude", "pi"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"codex", "opencode", "hermes", "bogus"} {
		if _, err := servedProviders(reg, []string{"claude", bad}, false); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	// The default list leaves out what is not installed here, and still refuses an unknown name.
	got, err = servedProviders(reg, []string{"claude", "pi", "codex", "opencode", "hermes"}, true)
	if err != nil || !reflect.DeepEqual(got, []string{"claude", "pi"}) {
		t.Fatalf("default without codex, opencode and hermes: %v %v", got, err)
	}
	if _, err := servedProviders(reg, []string{"claude", "bogus"}, true); err == nil {
		t.Error("unknown name accepted in the default list")
	}
	served := provider.NewRegistry()
	served.Register(pi.New(pi.Options{Dir: t.TempDir()}))
	served.Register(codex.New(codex.Options{Home: t.TempDir()}))
	served.Register(opencode.New(opencode.Options{StateDir: t.TempDir()}))
	served.Register(hermes.New(hermes.Options{Home: t.TempDir()}))
	if got, err := servedProviders(served, []string{"pi", "codex", "opencode", "hermes"}, true); err != nil ||
		!reflect.DeepEqual(got, []string{"pi", "codex", "opencode", "hermes"}) {
		t.Fatalf("default with codex, opencode and hermes: %v %v", got, err)
	}
}
