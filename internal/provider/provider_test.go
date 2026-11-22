package provider

import (
	"context"
	"errors"
	"testing"
)

type stub struct {
	name string
	ids  []string
}

func (s stub) Name() string                                             { return s.name }
func (s stub) Discover(context.Context, ListOptions) ([]Session, error) { return nil, nil }
func (s stub) Lookup(_ context.Context, id string) (Session, bool, error) {
	for _, x := range s.ids {
		if x == id {
			return Session{ID: id, Provider: s.name}, true, nil
		}
	}
	return Session{}, false, nil
}
func (s stub) Follow(context.Context, string) (Follower, error)             { return nil, nil }
func (s stub) History(context.Context, string, int) ([]HistoryEntry, error) { return nil, nil }
func (s stub) Raw(context.Context, string, int) ([]any, error)              { return nil, nil }
func (s stub) Info(context.Context) Info                                    { return Info{} }
func (s stub) Prompt(context.Context, PromptRequest) (string, error)        { return "", ErrNotImplemented }
func (s stub) Interrupt(context.Context, string) error                      { return ErrNotImplemented }
func (s stub) Permission(context.Context, string, string, string) error     { return ErrNotImplemented }
func (s stub) Question(context.Context, string, string, map[string]string) error {
	return ErrNotImplemented
}

func registry() *Registry {
	r := NewRegistry()
	r.Register(stub{name: "claude", ids: []string{"c1"}}, "claude-sync")
	r.Register(stub{name: "pi", ids: []string{"p1"}})
	r.Plan("codex")
	return r
}

func TestCheck(t *testing.T) {
	r := registry()
	for _, ok := range []string{"", "claude", "claude-sync", "pi"} {
		if err := r.Check(ok); err != nil {
			t.Errorf("Check(%q) = %v", ok, err)
		}
	}
	var unsup UnsupportedError
	if err := r.Check("codex"); !errors.As(err, &unsup) {
		t.Errorf("codex: %v", err)
	}
	err := r.Check("bogus")
	if err == nil || err.Error() != `Unsupported provider "bogus". Supported providers: claude, claude-sync, codex, pi` {
		t.Errorf("bogus: %v", err)
	}
}

func TestGetAlias(t *testing.T) {
	a, err := registry().Get("claude-sync")
	if err != nil || a.Name() != "claude" {
		t.Fatalf("alias: %v %v", a, err)
	}
}

func TestFindTriesOtherProviders(t *testing.T) {
	r := registry()
	a, s, err := r.Find(context.Background(), "claude", "p1")
	if err != nil || a.Name() != "pi" || s.ID != "p1" {
		t.Fatalf("Find = %v %v %v", a, s, err)
	}
	if _, _, err := r.Find(context.Background(), "", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}
