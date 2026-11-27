package main

import "testing"

func TestPickSession(t *testing.T) {
	list := []listedSession{ // newest first, as /api/sessions sorts them
		{ID: "cdx-1", Provider: "codex", Cwd: "/w"},
		{ID: "aaaa1111", Provider: "pi", Cwd: "/other"},
		{ID: "aaaa2222", Provider: "claude", Cwd: "/w"},
		{ID: "bbbb3333", Provider: "pi", Cwd: "/w"},
	}
	if s, err := pickSession(list, "", "/w"); err != nil || s.ID != "aaaa2222" {
		t.Fatalf("latest of the directory: %+v %v", s, err)
	}
	if s, err := pickSession(list, "bbbb", "/w"); err != nil || s.ID != "bbbb3333" {
		t.Fatalf("by prefix: %+v %v", s, err)
	}
	if _, err := pickSession(list, "aaaa", "/w"); err == nil {
		t.Fatal("an ambiguous prefix was accepted")
	}
	if _, err := pickSession(list, "", "/none"); err == nil {
		t.Fatal("a directory without sessions gave one")
	}
}
