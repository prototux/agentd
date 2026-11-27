package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/config"
)

// listedSession is the part of a /api/sessions item that resume needs.
type listedSession struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Cwd      string `json:"cwd"`
	Provider string `json:"provider"`
	Liveness string `json:"liveness"`
}

// resume is "agentd resume [id]": go on in this terminal with a session started elsewhere (usually on
// the phone). With no id it takes the most recent Claude or pi session of the current directory; an id
// may be shortened. The agent runs as "agentd claude|pi" does, and agentd serve ends its hosted copy
// once the terminal has the session open, so the phone keeps following it and its prompts are typed in
// here as the user's.
func resume(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 || (len(args) == 1 && strings.HasPrefix(args[0], "-")) {
		fmt.Fprintln(stderr, "usage: agentd resume [session id]")
		return 2
	}
	s, err := config.Parse(nil, os.Getenv, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "agentd resume:", err)
		return 2
	}
	cwd, _ := os.Getwd()
	want := ""
	if len(args) == 1 {
		want = args[0]
	}
	list, err := listSessions(s, want == "", cwd)
	if err != nil {
		fmt.Fprintf(stderr, "agentd resume: %v (is agentd serve running?)\n", err)
		return 1
	}
	sess, err := pickSession(list, want, cwd)
	if err != nil {
		fmt.Fprintln(stderr, "agentd resume:", err)
		return 1
	}
	if sess.Liveness == "terminal" {
		fmt.Fprintf(stderr, "agentd resume: session %s is already open in another terminal (resuming it here would fork it)\n", short(sess.ID))
		return 1
	}
	title := sess.Title
	if title == "" {
		title = "(untitled)"
	}
	fmt.Fprintf(stdout, "Resuming %s session %s: %s\n", sess.Provider, short(sess.ID), title)
	if sess.Cwd != "" && sess.Cwd != cwd {
		// Both agents look sessions up by directory, and the conversation's tools ran there.
		if err := os.Chdir(sess.Cwd); err != nil {
			fmt.Fprintln(stderr, "agentd resume:", err)
			return 1
		}
	}
	switch sess.Provider {
	case "claude":
		return wrap("claude", []string{"--resume", sess.ID}, stderr)
	case "pi":
		return wrap("pi", []string{"--session", sess.ID}, stderr)
	}
	fmt.Fprintf(stderr, "agentd resume: %s sessions cannot be resumed here (only claude and pi)\n", sess.Provider)
	return 1
}

// listSessions asks the local agentd serve (on loopback, as the hook relay does) for its sessions:
// those of cwd when inCwd, else the most recent ones.
func listSessions(s config.Settings, inCwd bool, cwd string) ([]listedSession, error) {
	q := url.Values{"limit": {"200"}}
	if inCwd {
		q.Set("cwd", cwd)
	}
	u := "http://127.0.0.1:" + strconv.Itoa(s.Port) + "/api/sessions?" + q.Encode()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing sessions: %s", resp.Status)
	}
	var body struct {
		Sessions []listedSession `json:"sessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Sessions, nil
}

// pickSession finds the session whose id starts with want, or, with no want, the most recent Claude or
// pi session of cwd (the list is newest first).
func pickSession(list []listedSession, want, cwd string) (listedSession, error) {
	resumable := func(x listedSession) bool { return x.Provider == "claude" || x.Provider == "pi" }
	if want == "" {
		for _, x := range list {
			if resumable(x) && x.Cwd == cwd {
				return x, nil
			}
		}
		return listedSession{}, errors.New("no Claude or pi session in this directory (give its id)")
	}
	var found []listedSession
	for _, x := range list {
		if strings.HasPrefix(x.ID, want) {
			found = append(found, x)
		}
	}
	switch len(found) {
	case 0:
		return listedSession{}, fmt.Errorf("no session %q among the 200 most recent", want)
	case 1:
		return found[0], nil
	}
	return listedSession{}, fmt.Errorf("%q matches %d sessions: give more of the id", want, len(found))
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
