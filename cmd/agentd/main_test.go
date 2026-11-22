package main

import (
	"reflect"
	"testing"

	"github.com/prototux/agentd/internal/claude"
	"github.com/prototux/agentd/internal/pi"
	"github.com/prototux/agentd/internal/provider"
)

func TestServedProviders(t *testing.T) {
	reg := provider.NewRegistry()
	reg.Register(claude.New(claude.Options{Home: t.TempDir()}), "claude-sync")
	reg.Register(pi.New(pi.Options{Dir: t.TempDir()}))
	reg.Plan("codex")
	got, err := servedProviders(reg, []string{"claude-sync", "pi", "claude"})
	if err != nil || !reflect.DeepEqual(got, []string{"claude", "pi"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"codex", "bogus"} {
		if _, err := servedProviders(reg, []string{"claude", bad}); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
