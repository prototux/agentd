package api

import (
	"bufio"
	"net/http"

	"github.com/prototux/agentd/internal/event"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/provider"
)

// errReadOnlyAgent answers a driving call that names an agent: agents are followed, not driven (S11).
const errReadOnlyAgent = "Agents are read-only: drive the session instead"

// namesAgent reports whether a driving call names an agent, in its body or its query.
func namesAgent(r *http.Request) bool {
	return body(r).str("agentId") != "" || r.URL.Query().Get("agentId") != ""
}

// agents is GET /api/sessions/:id/agents (S11): the session's subagents and workflow runs.
func (s *Server) agents(w http.ResponseWriter, r *http.Request) {
	a, sess, ok := s.find(w, r, r.URL.Query().Get("provider"), r.PathValue("id"))
	if !ok {
		return
	}
	agents, workflows := []event.Agent{}, []event.Workflow{}
	if _, has := a.(provider.AgentAdapter); has {
		if ag, wf, ok := s.Hub.Agents(r.Context(), sess.ID); ok {
			agents, workflows = append(agents, ag...), append(workflows, wf...)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessionId": sess.ID, "provider": sess.Provider, "agents": agents, "workflows": workflows,
	})
}

// streamID is the hub id that /events and /messages read: the session's, or with agentId one of its
// agents' (that agent's transcript, read-only). It writes the error answer itself.
func (s *Server) streamID(w http.ResponseWriter, r *http.Request, prov, id, agentID string) (string, bool) {
	if agentID == "" {
		return id, true
	}
	a, _, ok := s.find(w, r, prov, id)
	if !ok {
		return "", false
	}
	aa, has := a.(provider.AgentAdapter)
	if !has || !provider.ValidAgentID(agentID) || !aa.HasAgent(r.Context(), id, agentID) {
		writeError(w, http.StatusNotFound, provider.ErrAgentNotFound.Error())
		return "", false
	}
	return hub.AgentKey(id, agentID), true
}

// writeAgentEvent writes an agent_update or workflow_update. It is not a buffered message, so it has
// no id; the empty id field keeps an SSE reader from giving it the previous message's id (the last
// event id carries over to events that have no id field).
func writeAgentEvent(bw *bufio.Writer, data []byte) {
	bw.WriteString("id:\ndata: ")
	bw.Write(data)
	bw.WriteString("\n\n")
}
