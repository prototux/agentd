package pi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"net.prototux/agentd/internal/approval"
	"net.prototux/agentd/internal/event"
	"net.prototux/agentd/internal/hub"
	"net.prototux/agentd/internal/provider"
	"net.prototux/agentd/internal/testutil/fakepi"
)

func TestMain(m *testing.M) {
	if os.Getenv("AGENTD_FAKE") == "pi" {
		fakepi.Main()
	}
	os.Exit(m.Run())
}

func hostedPiAdapter(t *testing.T, configure ...func(*Options)) (*Adapter, *hub.Hub, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "pi-agent")
	var a *Adapter
	h := hub.New(func(ctx context.Context, id string) (provider.Follower, bool, error) {
		if _, ok, _ := a.Lookup(ctx, id); !ok {
			return nil, false, nil
		}
		f, err := a.Follow(ctx, id)
		return f, err == nil, err
	}, hub.Options{PollInterval: 10 * time.Millisecond, Retry: time.Millisecond})
	opts := Options{Dir: dir, Bin: os.Args[0], HostEnv: []string{"AGENTD_FAKE=pi", "PI_CODING_AGENT_DIR=" + dir},
		Sink: h, Broker: approval.NewBroker(h), ProcTTL: time.Nanosecond}
	for _, c := range configure {
		c(&opts)
	}
	a = New(opts)
	t.Cleanup(func() { a.Close(2 * time.Second); h.Close() })
	return a, h, root
}

func untilN(t *testing.T, h *hub.Hub, id string, ok func(event.Message) bool, n int) []event.Message {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var msgs []event.Message
		seen := 0
		for _, e := range h.After(id, 0) {
			msgs = append(msgs, e.Msg)
			if ok(e.Msg) {
				if seen++; seen == n {
					return msgs
				}
			}
		}
	}
	t.Fatalf("message never came: %s", typesOf(h, id))
	return nil
}

func typesOf(h *hub.Hub, id string) string {
	var msgs []event.Message
	for _, e := range h.After(id, 0) {
		msgs = append(msgs, e.Msg)
	}
	return types(msgs)
}

func isResult(m event.Message) bool { _, ok := m.(event.Result); return ok }

func lastResult(msgs []event.Message) event.Result { return msgs[len(msgs)-1].(event.Result) }

func TestHostedPi(t *testing.T) {
	a, h, root := hostedPiAdapter(t)
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "say hi", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := untilN(t, h, id, isResult, 1)
	if got := types(msgs); got != "user_prompt status:busy status:text_start text_delta status:text_end result" {
		t.Fatalf("sequence %s", got)
	}
	if r := lastResult(msgs); !r.Success || r.Text != "echo: say hi" || *r.InputTokens != 10 || *r.CostUsd != 0.002 {
		t.Fatalf("%+v", r)
	}
	if s, ok, _ := a.Lookup(ctx, id); !ok || s.Liveness != provider.Hosted || s.Drive.Prompt != provider.DriveHosted {
		t.Fatalf("%+v", s)
	}

	// A confirm dialog is a permission; select is a question.
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "confirm", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, func(m event.Message) bool { _, ok := m.(event.PermissionRequest); return ok }, 1)
	if pr := msgs[len(msgs)-1].(event.PermissionRequest); pr.ToolName != "Allow bash?" || pr.Description != "echo hi" {
		t.Fatalf("%+v", pr)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "pick one", SessionID: id}); err != nil { // queued
		t.Fatal(err)
	}
	if err := a.Permission(ctx, id, "", "allow"); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 2)); r.Text != "confirmed: true" {
		t.Fatalf("%+v", r)
	}
	untilN(t, h, id, func(m event.Message) bool { _, ok := m.(event.UserQuestion); return ok }, 1)
	if err := a.Question(ctx, id, "", map[string]string{"": "blue"}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 3)); r.Text != "picked: blue" {
		t.Fatalf("%+v", r)
	}

	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "sleep", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	untilN(t, h, id, func(m event.Message) bool { _, ok := m.(event.ToolStart); return ok }, 1)
	if err := a.Interrupt(ctx, id); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 4)
	if r := lastResult(msgs); r.Success || r.Text != "Interrupted by user" {
		t.Fatalf("%+v", r)
	}
	if te := msgs[len(msgs)-2].(event.ToolEnd); te.Summary != "sleep 20" || te.Detail.Output != "Command aborted" {
		t.Fatalf("%+v", te)
	}

	// After the process ends the session resumes from its file, without replaying it.
	a.Close(2 * time.Second)
	for deadline := time.Now().Add(5 * time.Second); a.IsHosted(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("still hosted")
		}
	}
	if s, ok, _ := a.Lookup(ctx, id); !ok || s.Liveness != provider.Ended {
		t.Fatalf("ended: %+v %v", s, ok)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "back", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 5)
	prompts := 0
	for _, m := range msgs {
		if _, ok := m.(event.UserPrompt); ok {
			prompts++
		}
	}
	if r := lastResult(msgs); r.Text != "echo: back" || prompts != 5 {
		t.Fatalf("result %+v, %d prompts: %s", r, prompts, types(msgs))
	}
}

// S8: a dialog the phone leaves unanswered is answered for it after ApprovalTimeout: confirm false,
// a question cancelled; the cards close with decision "expired" / no answers.
func TestHostedPiApprovalTimeout(t *testing.T) {
	a, h, root := hostedPiAdapter(t, func(o *Options) { o.ApprovalTimeout = 100 * time.Millisecond })
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "confirm", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	msgs := untilN(t, h, id, isResult, 1)
	if r := lastResult(msgs); r.Text != "confirmed: false" {
		t.Fatalf("%+v", r)
	}
	expired := false
	for _, m := range msgs {
		if pr, ok := m.(event.PermissionResult); ok {
			expired = pr.Decision == approval.Expired
		}
	}
	if !expired || a.opts.Broker.Pending(id) {
		t.Fatalf("expired %v: %s", expired, types(msgs))
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "pick", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 2)); r.Text != "picked: <nil>" {
		t.Fatalf("%+v", r)
	}
}

// S8: every hosted pi loads the approval extension agentd wrote, and its confirm reads as the tool call.
func TestHostedPiLoadsApprovalExtension(t *testing.T) {
	ext := filepath.Join(t.TempDir(), "agentd", "pi-approval.ts")
	a, h, root := hostedPiAdapter(t, func(o *Options) { o.Extension = ext })
	ctx := context.Background()
	id, err := a.Prompt(ctx, provider.PromptRequest{Text: "args", Cwd: root})
	if err != nil {
		t.Fatal(err)
	}
	if r := lastResult(untilN(t, h, id, isResult, 1)); !strings.Contains(r.Text, " -e "+ext) {
		t.Fatalf("%+v", r)
	}
	if b, err := os.ReadFile(ext); err != nil || string(b) != string(approvalExtension) {
		t.Fatalf("extension not written: %v", err)
	}
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "gate", SessionID: id}); err != nil {
		t.Fatal(err)
	}
	msgs := untilN(t, h, id, func(m event.Message) bool { _, ok := m.(event.PermissionRequest); return ok }, 1)
	if pr := msgs[len(msgs)-1].(event.PermissionRequest); pr.ToolName != "bash" || pr.Detail != "rm -rf build" {
		t.Fatalf("%+v", pr)
	}
	if err := a.Permission(ctx, id, "", "deny"); err != nil {
		t.Fatal(err)
	}
	msgs = untilN(t, h, id, isResult, 2)
	if r := lastResult(msgs); r.Text != "confirmed: false" {
		t.Fatalf("%+v", r)
	}
	for _, m := range msgs {
		if pr, ok := m.(event.PermissionResult); ok && (pr.Decision != "denied" || pr.Summary != "rm -rf build") {
			t.Fatalf("%+v", pr)
		}
	}

	// A hosted pi does not start when the extension cannot be written.
	blocked := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocked, nil, 0o600)
	a.opts.Extension = filepath.Join(blocked, "pi-approval.ts")
	if _, err := a.Prompt(ctx, provider.PromptRequest{Text: "hi", Cwd: root}); err == nil {
		t.Fatal("started without its approval extension")
	}
}

func TestInstallExtension(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "pi-approval.ts")
	if err := InstallExtension(path); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	di, _ := os.Stat(filepath.Dir(path))
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("modes %v %v", fi.Mode(), di.Mode())
	}
	// Changed or loosened copies are put back.
	os.WriteFile(path, []byte("export default function () {}\n"), 0o644)
	if err := InstallExtension(path); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	fi, _ = os.Stat(path)
	if string(b) != string(approvalExtension) || fi.Mode().Perm() != 0o600 {
		t.Fatalf("not rewritten: %v", fi.Mode())
	}
	os.Chmod(path, 0o644)
	if err := InstallExtension(path); err != nil {
		t.Fatal(err)
	}
	if fi, _ = os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}
