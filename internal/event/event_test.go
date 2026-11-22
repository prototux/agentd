package event

import (
	"encoding/json"
	"testing"
)

func TestEncodeAddsTypeAndID(t *testing.T) {
	cases := []struct {
		m    Message
		id   int64
		want string
	}{
		{TextDelta{Text: "hi"}, 0, `{"type":"text_delta","text":"hi"}`},
		{TextDelta{Text: "hi"}, 7, `{"id":7,"type":"text_delta","text":"hi"}`},
		{Status{State: StateIdle, SessionID: "s", Provider: "claude"}, 0, `{"type":"status","state":"idle","sessionId":"s","provider":"claude"}`},
		{Result{Success: true, Text: "done", DurationMs: Ptr[int64](5)}, 3, `{"id":3,"type":"result","success":true,"text":"done","durationMs":5}`},
		{ToolEnd{Name: "Bash", ToolID: "t", Summary: "ls", Detail: ToolDetail{Input: map[string]any{"command": "ls"}, Output: "a"}}, 0,
			`{"type":"tool_end","name":"Bash","toolId":"t","summary":"ls","detail":{"input":{"command":"ls"},"output":"a"}}`},
	}
	for _, c := range cases {
		got, err := Encode(c.m, c.id)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("Encode(%T) = %s, want %s", c.m, got, c.want)
		}
		if !json.Valid(got) {
			t.Errorf("invalid JSON %s", got)
		}
	}
}

// A message without fields must still be valid JSON.
type empty struct{}

func (empty) Type() string { return "x" }

func TestEncodeEmpty(t *testing.T) {
	got, _ := Encode(empty{}, 0)
	if string(got) != `{"type":"x"}` {
		t.Fatalf("got %s", got)
	}
	got, _ = Encode(empty{}, 2)
	if string(got) != `{"id":2,"type":"x"}` {
		t.Fatalf("got %s", got)
	}
}
