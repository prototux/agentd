package api

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/provider"
)

// policyJSON is GET /api/policy's body, and PUT's reply (the same shape, after the change).
type policyJSON struct {
	BashAutoAllow struct {
		Global    bool            `json:"global"`
		Providers map[string]bool `json:"providers"`
	} `json:"bashAutoAllow"`
	StillAsk []string `json:"stillAsk"`
}

func (s *Server) policyJSON() policyJSON {
	var j policyJSON
	j.BashAutoAllow.Global, j.BashAutoAllow.Providers = s.Policy.Snapshot()
	j.StillAsk = approval.StillAskLabels()
	return j
}

func (s *Server) policyGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.policyJSON())
}

// policyPut is PUT /api/policy: replaces the global switch and the provider overrides (a provider
// missing from "providers" inherits the global switch again); session overrides are untouched.
func (s *Server) policyPut(w http.ResponseWriter, r *http.Request) {
	raw, _ := body(r).fields["bashAutoAllow"].(map[string]any)
	if raw == nil {
		writeError(w, http.StatusBadRequest, "Missing 'bashAutoAllow'")
		return
	}
	global, _ := raw["global"].(bool)
	providers := map[string]bool{}
	if pm, ok := raw["providers"].(map[string]any); ok {
		for name, v := range pm {
			if !slices.Contains(approval.KnownProviders, name) {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("Unknown provider %q in bashAutoAllow.providers", name), "code": "unknown_provider"})
				return
			}
			on, ok := v.(bool)
			if !ok {
				writeError(w, http.StatusBadRequest, fmt.Sprintf("bashAutoAllow.providers.%s must be true or false", name))
				return
			}
			providers[name] = on
		}
	}
	if err := s.Policy.Set(global, providers); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.policyJSON())
}

// sessionPolicy is POST /api/sessions/{id}/policy: sets (true/false) or clears (null) that session's
// in-memory override.
func (s *Server) sessionPolicy(w http.ResponseWriter, r *http.Request) {
	_, sess, ok := s.find(w, r, r.URL.Query().Get("provider"), r.PathValue("id"))
	if !ok {
		return
	}
	v, present := body(r).fields["bashAutoAllow"]
	if !present {
		writeError(w, http.StatusBadRequest, "Missing 'bashAutoAllow'")
		return
	}
	switch x := v.(type) {
	case nil:
		s.Policy.SetSession(sess.ID, nil)
	case bool:
		s.Policy.SetSession(sess.ID, &x)
	default:
		writeError(w, http.StatusBadRequest, "'bashAutoAllow' must be true, false or null")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bashAutoAllow": s.sessionPolicyFields(sess)})
}

// sessionPolicyFields is one session's policy state: effective (what Broker.AutoAllow would use now)
// and its own override (null when it has none), for POST .../policy's reply.
func (s *Server) sessionPolicyFields(sess provider.Session) map[string]any {
	f := map[string]any{"effective": s.Policy.Effective(sess.ID, sess.Provider)}
	if v, ok := s.Policy.Session(sess.ID); ok {
		f["session"] = v
	} else {
		f["session"] = nil
	}
	return f
}

// bashAutoAllowFields is what /sessions and /status add about the policy: the effective value, and,
// only when the session has its own override, that override (an agentd extension, so the app can show
// and change it per session: routes.go).
func (s *Server) bashAutoAllowFields(sess provider.Session) (effective bool, sessionOverride *bool) {
	effective = s.Policy.Effective(sess.ID, sess.Provider)
	if v, ok := s.Policy.Session(sess.ID); ok {
		sessionOverride = &v
	}
	return effective, sessionOverride
}
