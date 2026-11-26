package approval

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

type sink struct {
	mu   sync.Mutex
	msgs []event.Message
}

func (s *sink) Publish(_ string, m ...event.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, m...)
}
func (s *sink) Touch(context.Context, string) {}

func (s *sink) types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, m := range s.msgs {
		out = append(out, m.Type())
	}
	return out
}

// waitPending waits until the broker holds a request for the session.
func waitPending(t *testing.T, b *Broker, id string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); !b.Pending(id); {
		if time.Now().After(deadline) {
			t.Fatal("request never became pending")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitPublished waits until the sink holds n messages.
func waitPublished(t *testing.T, s *sink, n int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); len(s.types()) < n; {
		if time.Now().After(deadline) {
			t.Fatalf("published %v, want %d messages", s.types(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPermissionRoundTrip(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	req := Request{SessionID: "s1", ToolName: "Bash", ToolUseID: "t1", Input: map[string]any{"command": "touch b.txt"},
		Suggestions: json.RawMessage(`[{"type":"addRules"}]`)}
	done := make(chan Answer)
	go func() {
		a, ok := b.Ask(context.Background(), req)
		if !ok {
			t.Error("not answered")
		}
		done <- a
	}()
	waitPending(t, b, "s1")
	if err := b.Permission("s1", "", "maybe"); err == nil || err.Error() != `Decision "maybe" was not offered` {
		t.Fatalf("bad decision: %v", err)
	}
	if err := b.Permission("other", "", Allow); err == nil || err.Error() != "No permission pending" {
		t.Fatalf("other session: %v", err)
	}
	if err := b.Question("s1", "", map[string]string{"": "x"}); err == nil || err.Error() != "No question pending" {
		t.Fatalf("question: %v", err)
	}
	if err := b.Permission("s1", "", AllowAlways); err != nil {
		t.Fatal(err)
	}
	if a := <-done; a.Decision != AllowAlways || !a.Allowed() {
		t.Fatalf("answer %+v", a)
	}
	got := s.types()
	if len(got) != 2 || got[0] != "permission_request" || got[1] != "permission_result" {
		t.Fatalf("published %v", got)
	}
	pr := s.msgs[0].(event.PermissionRequest)
	if pr.Detail != "touch b.txt" || len(pr.Options) != 3 || pr.Options[1].Key != AllowAlways || pr.Description != "touch b.txt" {
		t.Fatalf("request %+v", pr)
	}
	if res := s.msgs[1].(event.PermissionResult); res.Decision != "always" {
		t.Fatalf("result %+v", res)
	}
	if b.Pending("s1") {
		t.Fatal("still pending")
	}
}

func TestNoAlwaysWithoutSuggestions(t *testing.T) {
	opts := Options(Request{ToolName: "Bash"})
	if len(opts) != 2 || opts[0].Key != Allow || opts[1].Key != Deny {
		t.Fatalf("%+v", opts)
	}
}

func TestTimeoutPublishesNote(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, ok := b.Ask(ctx, Request{SessionID: "s", ToolName: "Bash", Note: "Answer in the terminal"}); ok {
		t.Fatal("answered")
	}
	if got := s.types(); len(got) != 3 || got[1] != "permission_result" || got[2] != "notification" {
		t.Fatalf("%v", got)
	}
	// The closing message names the request, so clients drop its card.
	req := s.msgs[0].(event.PermissionRequest)
	if res := s.msgs[1].(event.PermissionResult); res.Decision != Expired || req.ToolUseID == "" || res.ToolUseID != req.ToolUseID {
		t.Fatalf("request %+v, closing %+v", req, res)
	}
	if b.Pending("s") {
		t.Fatal("left pending")
	}
	if err := b.Permission("s", "", Allow); err == nil {
		t.Fatal("late answer accepted")
	}
}

// A hosted request the phone leaves unanswered past Request.Timeout ends as Expired: the asker denies.
func TestRequestTimeout(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	ans, ok := b.Ask(context.Background(), Request{SessionID: "s", ToolName: "Bash", Note: "unused", Timeout: 20 * time.Millisecond})
	if ok || ans.Decision != Expired {
		t.Fatalf("%+v %v", ans, ok)
	}
	if got := s.types(); len(got) != 3 || got[1] != "permission_result" || got[2] != "notification" {
		t.Fatalf("%v", got)
	}
	if res := s.msgs[1].(event.PermissionResult); res.Decision != Expired {
		t.Fatalf("%+v", res)
	}
	if n := s.msgs[2].(event.Notification); n.Message != "The phone did not answer within 20ms, so the request was denied" {
		t.Fatalf("%+v", n)
	}
	if b.Pending("s") {
		t.Fatal("left pending")
	}
	// Ended by its context before the timeout: not Expired, the asker does not deny on its own.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ans, ok := b.Ask(ctx, Request{SessionID: "s", Kind: Question, Timeout: time.Hour}); ok || ans.Decision == Expired {
		t.Fatalf("%+v %v", ans, ok)
	}
	// Answered in time: the timer does not fire later.
	go func() {
		for !b.Pending("q") {
			time.Sleep(time.Millisecond)
		}
		_ = b.Question("q", "", map[string]string{"": "x"})
	}()
	if _, ok := b.Ask(context.Background(), Request{SessionID: "q", Kind: Question, Questions: []event.Question{{Question: "Q"}}, Timeout: time.Hour}); !ok {
		t.Fatal("answer lost")
	}
	for d, want := range map[time.Duration]string{30 * time.Minute: "30m", time.Hour: "1h", 90 * time.Second: "1m30s", 10 * time.Second: "10s"} {
		if got := shortDuration(d); got != want {
			t.Errorf("%v: %q", d, got)
		}
	}
}

func TestQuestionKeys(t *testing.T) {
	qs := []event.Question{{Question: "Tea or coffee?", Header: "Beverage"}, {Question: "Sugar?"}}
	for _, tc := range []struct {
		in   map[string]string
		want map[string]string
	}{
		{map[string]string{"Tea or coffee?": "Tea", "Sugar?": "No"}, map[string]string{"Tea or coffee?": "Tea", "Sugar?": "No"}},
		{map[string]string{"Beverage": "Coffee", "1": "Yes"}, map[string]string{"Tea or coffee?": "Coffee", "Sugar?": "Yes"}},
		{map[string]string{"": "Tea"}, map[string]string{"Tea or coffee?": "Tea", "Sugar?": "Tea"}},
	} {
		got, err := Resolve(qs, tc.in)
		if err != nil || len(got) != len(tc.want) || got["Tea or coffee?"] != tc.want["Tea or coffee?"] || got["Sugar?"] != tc.want["Sugar?"] {
			t.Errorf("%v: %v %v", tc.in, got, err)
		}
	}
	if _, err := Resolve(qs, map[string]string{"Beverage": "Tea"}); err == nil {
		t.Error("missing answer accepted")
	}

	s := &sink{}
	b := NewBroker(s)
	done := make(chan Answer)
	go func() {
		a, _ := b.Ask(context.Background(), Request{SessionID: "q", Kind: Question, ToolName: "AskUserQuestion", Questions: qs[:1], ToolUseID: "t"})
		done <- a
	}()
	waitPending(t, b, "q")
	if err := b.Permission("q", "", Allow); err == nil {
		t.Fatal("permission answered a question")
	}
	if err := b.Question("q", "", map[string]string{"": "Coffee"}); err != nil {
		t.Fatal(err)
	}
	if a := <-done; a.Answers["Tea or coffee?"] != "Coffee" {
		t.Fatalf("%+v", a)
	}
	if got := s.types(); got[0] != "user_question" || got[1] != "question_answer" {
		t.Fatalf("%v", got)
	}
}

// An auto-allowed command publishes exactly one permission_result (Auto, Decision allowed), never a
// permission_request: the phone never sees a card for it.
func TestPolicyAutoAllows(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	b.Policy = NewPolicy("")
	if err := b.Policy.Set(true, nil); err != nil {
		t.Fatal(err)
	}
	req := Request{SessionID: "s", Provider: "claude", ToolName: "Bash", ToolUseID: "t1", Input: map[string]any{"command": "touch b.txt"}}
	ans, ok := b.Ask(context.Background(), req)
	if !ok || ans.Decision != Allow {
		t.Fatalf("%+v %v", ans, ok)
	}
	if got := s.types(); len(got) != 1 || got[0] != "permission_result" {
		t.Fatalf("published %v", got)
	}
	res := s.msgs[0].(event.PermissionResult)
	if !res.Auto || res.Decision != "allowed" || res.ToolUseID != "t1" {
		t.Fatalf("%+v", res)
	}
	if b.Pending("s") {
		t.Fatal("left pending")
	}
}

// A still-ask command, a non-shell tool and a Question are not decided by the policy: they go to the
// phone as without one.
func TestPolicyLeavesSomeToThePhone(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	b.Policy = NewPolicy("")
	if err := b.Policy.Set(true, nil); err != nil {
		t.Fatal(err)
	}
	for name, req := range map[string]Request{
		"still-ask command": {SessionID: "s1", Provider: "claude", ToolName: "Bash", Input: map[string]any{"command": "rm -rf /tmp/x"}},
		"non-shell tool":    {SessionID: "s2", Provider: "claude", ToolName: "Read", Input: map[string]any{"path": "/x"}},
		"question":          {SessionID: "s3", Provider: "claude", ToolName: "AskUserQuestion", Kind: Question, Questions: []event.Question{{Question: "Q"}}},
	} {
		done := make(chan Answer, 1)
		go func() {
			a, _ := b.Ask(context.Background(), req)
			done <- a
		}()
		waitPending(t, b, req.SessionID)
		if req.Kind == Question {
			if err := b.Question(req.SessionID, "", map[string]string{"": "x"}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		} else if err := b.Permission(req.SessionID, "", Allow); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		<-done
	}
}

func TestQuestionsDecode(t *testing.T) {
	var input map[string]any
	_ = json.Unmarshal([]byte(`{"questions":[{"question":"Tea or coffee?","header":"Beverage","options":[{"label":"Tea","description":"Tea"}],"multiSelect":false}]}`), &input)
	qs := Questions(input)
	if len(qs) != 1 || qs[0].Header != "Beverage" || qs[0].Options[0].Label != "Tea" {
		t.Fatalf("%+v", qs)
	}
}

// Two requests pending in one session: an answer that names none is refused, an answer names its
// request, and a stale id never falls through to another request.
func TestAnswerGoesToTheNamedRequest(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	answers := map[string]chan Answer{"tA": make(chan Answer, 1), "tB": make(chan Answer, 1)}
	for n, id := range []string{"tA", "tB"} { // A first, then B
		go func() {
			a, _ := b.Ask(context.Background(), Request{SessionID: "s", ToolName: "Bash", ToolUseID: id, Input: map[string]any{"command": id}})
			answers[id] <- a
		}()
		waitPublished(t, s, n+1)
	}
	var stale provider.StaleError
	if err := b.Permission("s", "", Allow); !errors.As(err, &stale) {
		t.Fatalf("ambiguous answer: %v", err)
	}
	if err := b.Permission("s", "tB", Deny); err != nil {
		t.Fatal(err)
	}
	if a := <-answers["tB"]; a.Decision != Deny {
		t.Fatalf("B got %+v", a)
	}
	if err := b.Permission("s", "tB", Allow); !errors.As(err, &stale) {
		t.Fatalf("answer to an ended request: %v", err)
	}
	select {
	case a := <-answers["tA"]:
		t.Fatalf("A answered by another request's decision: %+v", a)
	default:
	}
	// One left: an answer without an id is unambiguous again.
	if err := b.Permission("s", "", Allow); err != nil {
		t.Fatal(err)
	}
	if a := <-answers["tA"]; a.Decision != Allow {
		t.Fatalf("A got %+v", a)
	}
}

// A request without a tool_use_id (hook calls) gets one, and two such requests get different ones.
func TestRequestIDsAreMadeUp(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.Ask(ctx, Request{SessionID: "s", ToolName: "Bash"})
	go b.Ask(ctx, Request{SessionID: "s", ToolName: "Bash"})
	waitPublished(t, s, 2)
	s.mu.Lock()
	a, c := s.msgs[0].(event.PermissionRequest).ToolUseID, s.msgs[1].(event.PermissionRequest).ToolUseID
	s.mu.Unlock()
	if a == "" || c == "" || a == c {
		t.Fatalf("ids %q %q", a, c)
	}
}

// An answer that names no request must not reach one that opened after another ended unanswered (the
// card a client still shows) or was just answered (a repeated tap): it needs the toolUseId then.
func TestAnswerWithoutIDAfterAnEndedRequest(t *testing.T) {
	s := &sink{}
	b := NewBroker(s)
	var mu sync.Mutex
	now := time.Now()
	b.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	ask := func(id string, kind Kind, ctx context.Context) chan Answer {
		done := make(chan Answer, 1)
		n := len(s.types())
		go func() {
			a, _ := b.Ask(ctx, Request{SessionID: "s", Kind: kind, ToolName: "Bash", ToolUseID: id, Timeout: time.Hour,
				Questions: []event.Question{{Question: "Q"}}, Input: map[string]any{"command": id}})
			done <- a
		}()
		waitPublished(t, s, n+1)
		return done
	}
	var stale provider.StaleError

	// A ends unanswered (expired, cancelled), then B opens: Allow without an id is refused.
	ctx, cancel := context.WithCancel(context.Background())
	a := ask("A", Permission, ctx)
	cancel()
	<-a
	advance(time.Second)
	bAns := ask("B", Permission, context.Background())
	if err := b.Permission("s", "", Allow); !errors.As(err, &stale) {
		t.Fatalf("id-less answer went to the unseen request: %v", err)
	}
	// A question is apart: the expired permission does not hold it.
	q := ask("Q1", Question, context.Background())
	if err := b.Question("s", "", map[string]string{"": "x"}); err != nil {
		t.Fatal(err)
	}
	<-q
	// After the guard, or with the id, B is answered.
	advance(unansweredGuard)
	if err := b.Permission("s", "", Deny); err != nil {
		t.Fatal(err)
	}
	if got := <-bAns; got.Decision != Deny {
		t.Fatalf("B got %+v", got)
	}

	// B was just answered and C opens: a repeated tap is refused, C's id works.
	advance(time.Millisecond)
	c := ask("C", Permission, context.Background())
	if err := b.Permission("s", "", Allow); !errors.As(err, &stale) {
		t.Fatalf("repeated tap went to C: %v", err)
	}
	if err := b.Permission("s", "C", Allow); err != nil {
		t.Fatal(err)
	}
	if got := <-c; got.Decision != Allow {
		t.Fatalf("C got %+v", got)
	}
	// A request that was pending before the other one ended was seen: no guard.
	d := ask("D", Permission, context.Background())
	advance(answeredGuard)
	e := ask("E", Permission, context.Background())
	if err := b.Permission("s", "E", Deny); err != nil {
		t.Fatal(err)
	}
	<-e
	if err := b.Permission("s", "", Allow); err != nil {
		t.Fatalf("D was on screen before E ended: %v", err)
	}
	<-d
	// Old closures are forgotten.
	advance(2 * unansweredGuard)
	ctx, cancel = context.WithCancel(context.Background())
	f := ask("F", Permission, ctx)
	cancel()
	<-f
	b.mu.Lock()
	n := len(b.closed)
	b.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d closures kept", n)
	}
}
