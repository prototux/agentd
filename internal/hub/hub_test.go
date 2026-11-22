package hub

import (
	"context"
	"sync"
	"testing"
	"time"

	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/provider"
)

func TestIDsAreMonotonicAcrossSessions(t *testing.T) {
	h := New(nil, Options{})
	h.Publish("a", event.TextDelta{Text: "1"})
	h.Publish("b", event.TextDelta{Text: "2"})
	h.Publish("a", event.TextDelta{Text: "3"})
	a := h.After("a", 0)
	if len(a) != 2 || a[0].ID != 1 || a[1].ID != 3 || string(a[1].JSON) != `{"type":"text_delta","text":"3"}` {
		t.Fatalf("a = %+v", a)
	}
	if got := h.After("a", 1); len(got) != 1 || got[0].ID != 3 {
		t.Fatalf("after 1: %+v", got)
	}
}

func TestRingBufferKeepsTurnStart(t *testing.T) {
	h := New(nil, Options{})
	for i := 0; i < BufferSize+10; i++ {
		h.Publish("s", event.TextDelta{Text: "x"})
	}
	if n := len(h.After("s", 0)); n != BufferSize {
		t.Fatalf("idle buffer has %d", n)
	}
	// A turn longer than the buffer keeps its start.
	h.Publish("s", event.UserPrompt{Text: "go"}, event.Status{State: event.StateBusy})
	start := h.After("s", 0)[BufferSize-2].ID // the user_prompt
	for i := 0; i < BufferSize; i++ {
		h.Publish("s", event.TextDelta{Text: "y"})
	}
	got := h.After("s", 0)
	if got[0].ID != start {
		t.Fatalf("turn start evicted: first id %d, start %d", got[0].ID, start)
	}
	// Once idle, the buffer shrinks back to its size.
	h.Publish("s", event.Status{State: event.StateIdle})
	h.Publish("s", event.TextDelta{Text: "z"})
	if n := len(h.After("s", 0)); n != BufferSize {
		t.Fatalf("after turn: %d", n)
	}
}

func TestStatusDedupAndState(t *testing.T) {
	h := New(nil, Options{})
	if _, ok := h.State("s"); ok {
		t.Fatal("unknown session has a state")
	}
	h.Publish("s", event.Status{State: event.StateBusy}, event.Status{State: event.StateBusy})
	if n := len(h.After("s", 0)); n != 1 {
		t.Fatalf("duplicate busy kept: %d", n)
	}
	if st, _ := h.State("s"); st != event.SessionBusy {
		t.Fatal(st)
	}
	h.Publish("s", event.PermissionRequest{ToolName: "Bash"})
	if st, _ := h.State("s"); st != event.SessionAwaiting {
		t.Fatal(st)
	}
	h.Publish("s", event.PermissionResult{Decision: "allowed"})
	if st, _ := h.State("s"); st != event.SessionBusy {
		t.Fatal(st)
	}
	h.Publish("s", event.Status{State: event.StateIdle})
	if st, ok := h.State("s"); st != event.SessionIdle || !ok {
		t.Fatal(st)
	}
}

func TestSubscribeReplayThenLive(t *testing.T) {
	h := New(nil, Options{})
	h.Publish("s", event.TextDelta{Text: "old"})
	sub, backlog := h.Subscribe(context.Background(), "s")
	defer sub.Close()
	if len(backlog) != 1 {
		t.Fatalf("backlog %d", len(backlog))
	}
	h.Publish("s", event.TextDelta{Text: "new"})
	select {
	case e := <-sub.C():
		if e.ID != 2 {
			t.Fatalf("live id %d", e.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("no live message")
	}
}

func TestSlowSubscriberIsDropped(t *testing.T) {
	h := New(nil, Options{})
	sub, _ := h.Subscribe(context.Background(), "s")
	for i := 0; i < subscriberQueue+1; i++ {
		h.Publish("s", event.TextDelta{Text: "x"})
	}
	n := 0
	for range sub.C() {
		n++
	}
	if n != subscriberQueue {
		t.Fatalf("got %d before close", n)
	}
	sub.Close() // closing twice is fine
}

type fakeFollower struct {
	mu    sync.Mutex
	polls int
	next  []event.Message
}

func (f *fakeFollower) Poll(context.Context) ([]event.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	m := f.next
	f.next = nil
	if f.polls == 1 {
		return []event.Message{event.UserPrompt{Text: "backlog"}}, nil
	}
	return m, nil
}

func TestFollowLifecycle(t *testing.T) {
	ff := &fakeFollower{}
	calls := 0
	h := New(func(_ context.Context, id string) (provider.Follower, bool, error) {
		calls++
		return ff, id == "s", nil
	}, Options{PollInterval: 5 * time.Millisecond, Grace: 30 * time.Millisecond})
	defer h.Close()

	// The first touch loads the backlog synchronously.
	h.Touch(context.Background(), "s")
	if got := h.After("s", 0); len(got) != 1 {
		t.Fatalf("backlog not loaded: %+v", got)
	}
	if !h.Following("s") {
		t.Fatal("not following")
	}
	ff.mu.Lock()
	ff.next = []event.Message{event.TextDelta{Text: "live"}}
	ff.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for len(h.After("s", 0)) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(h.After("s", 0)) != 2 {
		t.Fatal("live message not polled")
	}
	// Nobody watches: following stops after the grace period, the buffer stays.
	for h.Following("s") && time.Now().Before(deadline.Add(time.Second)) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.Following("s") {
		t.Fatal("still following after grace")
	}
	// Watching again resumes the same follower: no second backlog.
	sub, backlog := h.Subscribe(context.Background(), "s")
	defer sub.Close()
	if len(backlog) != 2 || calls != 1 {
		t.Fatalf("backlog %d, follower created %d times", len(backlog), calls)
	}
	// Unknown ids get no follower, and are not retried before the retry delay.
	h.Touch(context.Background(), "unknown")
	h.Touch(context.Background(), "unknown")
	if calls != 2 || h.Following("unknown") {
		t.Fatalf("calls %d", calls)
	}
}
