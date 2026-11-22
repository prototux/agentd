package api

import (
	"bufio"
	"net/http"
	"strconv"
	"time"

	"net.prototux/agentd/internal/provider"
)

// sseWriteTimeout bounds one write to an SSE client.
const sseWriteTimeout = 30 * time.Second

// events is the SSE stream (API reference §4): ":ok" at once, the buffer when needReplay=true, then
// each new message as "id: <n>\ndata: <json>\n\n", and ":heartbeat" every 15 s.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("sessionId")
	if id == "" {
		writeError(w, http.StatusBadRequest, "Missing 'sessionId' query parameter")
		return
	}
	if err := s.Registry.Check(q.Get("provider")); err != nil {
		writeProviderError(w, err)
		return
	}
	if !provider.ValidID(id) {
		writeProviderError(w, provider.ErrNotFound)
		return
	}
	rc := http.NewResponseController(w)
	// A stream lives as long as the client keeps it, but each write must finish in time: a client that
	// stops reading would otherwise hold this goroutine until TCP gives up.
	deadline := func() { _ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) }
	deadline()

	sub, backlog := s.Hub.Subscribe(r.Context(), id)
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	bw := bufio.NewWriterSize(w, 32<<10)
	flush := func() bool {
		deadline()
		if bw.Flush() != nil {
			return false
		}
		return rc.Flush() == nil
	}
	bw.WriteString(":ok\n\n")
	if replay := q.Get("needReplay"); replay == "true" || replay == "1" {
		for _, e := range backlog {
			writeEvent(bw, e.ID, e.JSON)
		}
	}
	if !flush() {
		return
	}

	beat := time.NewTicker(s.Heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			deadline()
			bw.WriteString(":heartbeat\n\n")
		case e, ok := <-sub.C():
			deadline() // bw may flush on its own when full
			if !ok {
				return // fell too far behind: the client reconnects and replays
			}
			writeEvent(bw, e.ID, e.JSON)
			// Send what else is already queued in the same write.
			for drained := false; !drained; {
				select {
				case e, ok := <-sub.C():
					if !ok {
						flush()
						return
					}
					writeEvent(bw, e.ID, e.JSON)
				default:
					drained = true
				}
			}
		}
		if !flush() {
			return
		}
	}
}

func writeEvent(bw *bufio.Writer, id int64, data []byte) {
	bw.WriteString("id: ")
	bw.WriteString(strconv.FormatInt(id, 10))
	bw.WriteString("\ndata: ")
	bw.Write(data)
	bw.WriteString("\n\n")
}
