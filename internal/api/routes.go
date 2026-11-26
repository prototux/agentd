package api

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/provider"
)

const (
	defaultListLimit = 10
	maxListLimit     = 500
	historyLimit     = 10 // /history caps limit at 10
	debugLimit       = 200
)

// sessionJSON is one /sessions item: even-terminal's fields plus agentd's liveness and drive.
type sessionJSON struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Timestamp  string `json:"timestamp"`
	Cwd        string `json:"cwd"`
	Provider   string `json:"provider"`
	Status     string `json:"status"`
	Liveness   string `json:"liveness"`
	Drive      string `json:"drive"`
	CanApprove bool   `json:"canApprove"`
	// Experimental (agentd extension) marks a provider adapter never run against the real agent.
	Experimental bool `json:"experimental,omitempty"`
	// BashAutoAllow and BashAutoAllowSession are the "always allow Bash" policy (agentd extension):
	// the effective value, and, only when this session has its own override, that override.
	BashAutoAllow        bool  `json:"bashAutoAllow"`
	BashAutoAllowSession *bool `json:"bashAutoAllowSession,omitempty"`
}

func (s *Server) toJSON(sess provider.Session) sessionJSON {
	eff, override := s.bashAutoAllowFields(sess)
	return sessionJSON{
		ID: sess.ID, Title: sess.Title, Timestamp: timestamp(sess.Updated), Cwd: sess.Cwd, Provider: sess.Provider,
		Status: sess.Status, Liveness: string(sess.Liveness), Drive: sess.Drive.Prompt, CanApprove: sess.Drive.CanApprove,
		Experimental: sess.Experimental, BashAutoAllow: eff, BashAutoAllowSession: override,
	}
}

// timestamp formats like even-terminal: ISO-8601 UTC with milliseconds.
func timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func intParam(r *http.Request, name string, def int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// adapters returns the adapters a /sessions request lists: the named provider, or the configured
// SessionProviders (all of them when none are configured).
func (s *Server) adapters(name string) ([]provider.Adapter, error) {
	if name == "" && len(s.SessionProviders) == 0 {
		return s.Registry.All(), nil
	}
	if name == "" {
		out := make([]provider.Adapter, 0, len(s.SessionProviders))
		for _, n := range s.SessionProviders {
			a, err := s.Registry.Get(n)
			if err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		return out, nil
	}
	a, err := s.Registry.Get(name)
	if err != nil {
		return nil, err
	}
	return []provider.Adapter{a}, nil
}

func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := min(intParam(r, "limit", defaultListLimit), maxListLimit)
	adapters, err := s.adapters(q.Get("provider"))
	if err != nil {
		// As even-terminal: a provider that cannot list answers 200 with an empty list and the reason.
		writeJSON(w, http.StatusOK, map[string]any{"sessions": []sessionJSON{}, "error": err.Error()})
		return
	}
	var all []provider.Session
	var errs []error
	for _, a := range adapters {
		list, err := a.Discover(r.Context(), provider.ListOptions{Cwd: q.Get("cwd"), Limit: limit})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		all = append(all, list...)
	}
	slices.SortStableFunc(all, func(x, y provider.Session) int { return y.Updated.Compare(x.Updated) })
	all = all[:min(len(all), limit)]
	out := make([]sessionJSON, 0, len(all))
	for _, x := range all {
		out = append(out, s.toJSON(x))
	}
	resp := map[string]any{"sessions": out}
	if len(errs) > 0 {
		resp["error"] = errors.Join(errs...).Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("provider")
	if name == "" {
		name = s.DefaultProvider
	}
	a, err := s.Registry.Get(name)
	if err != nil {
		writeCodedError(w, http.StatusNotImplemented, "provider_unsupported", err.Error())
		return
	}
	info := a.Info(r.Context())
	account := map[string]string{}
	for k, v := range map[string]string{"email": info.Email, "organization": info.Organization, "subscriptionType": info.SubscriptionType} {
		if v != "" {
			account[k] = v
		}
	}
	resp := map[string]any{
		"account":  account,
		"model":    cmp.Or(info.Model, "Unknown"),
		"version":  cmp.Or(info.Version, "Unknown"),
		"provider": a.Name(),
		"extra":    map[string]string{"expose": s.Expose},
		// providers is an agentd extension: what this server knows and runs, for a client's picker.
		"server": map[string]any{"name": "agentd", "version": s.Version, "providers": s.Registry.Providers()},
		// policy (agentd extension) says the "always allow Bash" API exists, so the app can hide its UI
		// on even-terminal, which has no such thing.
		"policy": true,
	}
	if info.Experimental {
		resp["experimental"] = true // agentd extension, as on sessions
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) updateCheck(w http.ResponseWriter, r *http.Request) {
	// agentd does not call out to a registry: nothing to compare against.
	writeJSON(w, http.StatusOK, map[string]any{
		"packageName": "agentd", "currentVersion": s.Version, "newestVersion": nil, "updateAvailable": nil,
		"checkedAt": timestamp(time.Now()),
	})
}

// find resolves a session for a route that needs one; it writes the error answer itself.
func (s *Server) find(w http.ResponseWriter, r *http.Request, name, id string) (provider.Adapter, provider.Session, bool) {
	if err := s.Registry.Check(name); err != nil {
		writeProviderError(w, err)
		return nil, provider.Session{}, false
	}
	a, sess, err := s.Registry.Find(r.Context(), name, id)
	if err != nil {
		writeProviderError(w, err)
		return nil, provider.Session{}, false
	}
	return a, sess, true
}

// state is the session state to report: the live one for a terminal session, else what the buffer
// says (idle when it knows nothing).
func (s *Server) state(sess provider.Session) string {
	if sess.Liveness == provider.Terminal || sess.Liveness == provider.Hosted {
		return cmp.Or(sess.Status, event.SessionIdle)
	}
	if st, ok := s.Hub.State(sess.ID); ok {
		return st
	}
	return event.SessionIdle
}

func (s *Server) prompt(w http.ResponseWriter, r *http.Request) {
	b := body(r)
	if namesAgent(r) {
		writeError(w, http.StatusBadRequest, errReadOnlyAgent)
		return
	}
	text := b.str("text")
	if text == "" {
		writeError(w, http.StatusBadRequest, "Missing 'text' field")
		return
	}
	req := provider.PromptRequest{Text: text, SessionID: b.str("sessionId"), Cwd: b.str("cwd"), Force: b.flag("force"), Fork: b.flag("fork"),
		Model: b.str("model"), Drive: b.str("drive")}
	var a provider.Adapter
	if req.SessionID != "" {
		var ok bool
		if a, _, ok = s.find(w, r, b.str("provider"), req.SessionID); !ok {
			return
		}
	} else {
		var err error
		if a, err = s.Registry.Get(cmp.Or(b.str("provider"), s.DefaultProvider)); err != nil {
			writeProviderError(w, err)
			return
		}
	}
	id, err := a.Prompt(r.Context(), req)
	if err != nil {
		writeProviderError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "sessionId": id, "provider": a.Name()})
}

// sessionPost validates the sessionId of a driving POST and resolves the session.
func (s *Server) sessionPost(w http.ResponseWriter, r *http.Request) (provider.Adapter, string, bool) {
	b := body(r)
	id := b.str("sessionId")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing 'sessionId'")
		return nil, "", false
	}
	a, _, ok := s.find(w, r, b.str("provider"), id)
	return a, id, ok
}

func (s *Server) permissionResponse(w http.ResponseWriter, r *http.Request) {
	a, id, ok := s.sessionPost(w, r)
	if !ok {
		return
	}
	decision := body(r).str("decision")
	if decision == "" {
		writeError(w, http.StatusBadRequest, "Missing 'decision'")
		return
	}
	// toolUseId (agentd extension) names the request; without it only a lone pending one is answered.
	s.answer(w, a.Permission(r.Context(), id, body(r).str("toolUseId"), decision))
}

func (s *Server) questionResponse(w http.ResponseWriter, r *http.Request) {
	a, id, ok := s.sessionPost(w, r)
	if !ok {
		return
	}
	raw := body(r).str("answer")
	if raw == "" {
		writeError(w, http.StatusBadRequest, "Missing 'answer'")
		return
	}
	// A JSON object {question: answer}; plain text applies to every pending question (key "").
	answers := map[string]string{}
	if json.Unmarshal([]byte(raw), &answers) != nil {
		answers = map[string]string{"": raw}
	}
	s.answer(w, a.Question(r.Context(), id, body(r).str("toolUseId"), answers))
}

func (s *Server) interrupt(w http.ResponseWriter, r *http.Request) {
	if namesAgent(r) {
		writeError(w, http.StatusBadRequest, errReadOnlyAgent)
		return
	}
	a, id, ok := s.sessionPost(w, r)
	if !ok {
		return
	}
	s.answer(w, a.Interrupt(r.Context(), id))
}

func (s *Server) answer(w http.ResponseWriter, err error) {
	if err != nil {
		writeProviderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("sessionId")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing 'sessionId'")
		return
	}
	_, sess, ok := s.find(w, r, q.Get("provider"), id)
	if !ok {
		return
	}
	eff, override := s.bashAutoAllowFields(sess)
	resp := map[string]any{
		"state": s.state(sess), "sessionId": sess.ID, "provider": sess.Provider,
		"liveness": sess.Liveness, "drive": sess.Drive.Prompt, "canApprove": sess.Drive.CanApprove,
		"bashAutoAllow": eff,
	}
	if override != nil {
		resp["bashAutoAllowSession"] = *override
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("sessionId")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing 'sessionId'")
		return
	}
	if err := s.Registry.Check(q.Get("provider")); err != nil {
		writeProviderError(w, err)
		return
	}
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	state := event.SessionIdle
	var prov any // null for a session no provider knows, as even-terminal
	agentID := q.Get("agentId")
	key := id
	if agentID != "" { // one agent's transcript (S11): the session must exist, and the agent
		var ok bool
		if key, ok = s.streamID(w, r, q.Get("provider"), id, agentID); !ok {
			return
		}
	}
	if _, sess, err := s.Registry.Find(r.Context(), q.Get("provider"), id); err == nil {
		s.Hub.Touch(r.Context(), key)
		state, prov = s.state(sess), sess.Provider
		if agentID != "" {
			state = event.SessionIdle
			if st, ok := s.Hub.State(key); ok {
				state = st
			}
		}
	}
	var b bytes.Buffer
	b.WriteString(`{"messages":[`)
	entries := s.Hub.After(key, after)
	for i, e := range entries {
		if i > 0 {
			b.WriteByte(',')
		}
		data, _ := event.Encode(e.Msg, e.ID)
		b.Write(data)
	}
	b.WriteString(`],`)
	resp := map[string]any{"state": state, "sessionId": id, "provider": prov}
	if agentID != "" {
		resp["agentId"] = agentID
		// An agent has no history to page: say when its buffer no longer holds the start asked for.
		if len(entries) > 0 && entries[0].ID > after+1 {
			resp["truncated"] = true
		}
	}
	tail, _ := json.Marshal(resp)
	b.Write(tail[1:])
	writeRaw(w, http.StatusOK, b.Bytes())
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := s.Registry.Check(q.Get("provider")); err != nil {
		writeProviderError(w, err)
		return
	}
	limit := min(intParam(r, "limit", historyLimit), historyLimit)
	a, _, err := s.Registry.Find(r.Context(), q.Get("provider"), r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"history": []provider.HistoryEntry{}})
		return
	}
	h, err := a.History(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": h})
}

func (s *Server) debugThread(w http.ResponseWriter, r *http.Request) {
	a, sess, ok := s.find(w, r, r.URL.Query().Get("provider"), r.PathValue("id"))
	if !ok {
		return
	}
	records, err := a.Raw(r.Context(), sess.ID, intParam(r, "limit", debugLimit))
	if err != nil {
		writeProviderError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessionId": sess.ID, "provider": sess.Provider, "records": records})
}

func (s *Server) debugStatus(w http.ResponseWriter, r *http.Request) {
	_, sess, ok := s.find(w, r, r.URL.Query().Get("provider"), r.PathValue("id"))
	if !ok {
		return
	}
	bufState, known := s.Hub.State(sess.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": sess.ID, "provider": sess.Provider, "status": s.state(sess),
		"liveness": sess.Liveness, "drive": sess.Drive.Prompt, "canApprove": sess.Drive.CanApprove,
		"pid": sess.PID, "path": sess.Path, "following": s.Hub.Following(sess.ID),
		"bufferState": map[string]any{"state": bufState, "known": known},
	})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"codex":  map[string]any{"subscribedSessions": []string{}},
		"agentd": map[string]any{"following": s.Hub.FollowedSessions()},
	})
}

func (s *Server) codexAppServer(w http.ResponseWriter, r *http.Request) {
	writeProviderError(w, provider.UnsupportedError{Name: "codex"})
}
