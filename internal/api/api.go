// Package api serves the even-terminal HTTP API (even-terminal-api.md §3 and §4) on top of the
// provider adapters and the hub. Error bodies follow the observed shapes: {"error":"text"} on most
// routes, {"error":{"code","message"}} for authentication and /info.
package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prototux/agentd/internal/approval"
	"github.com/prototux/agentd/internal/hub"
	"github.com/prototux/agentd/internal/provider"
)

// Server is the HTTP API.
type Server struct {
	Token           string
	Registry        *provider.Registry
	Hub             *hub.Hub
	Version         string // agentd version
	Expose          string // /info extra.expose
	DefaultProvider string
	// SessionProviders are the providers GET /sessions merges without ?provider= (empty: all). The
	// names must be served by Registry (cmd/agentd checks them at start).
	SessionProviders []string
	AllowCORS        bool
	Log              *slog.Logger
	// LogRequests logs every request (failed authentication is always logged).
	LogRequests bool
	// Heartbeat is the SSE comment period (15 s).
	Heartbeat time.Duration
	// Policy is the "always allow Bash" policy (nil: Handler makes an in-memory, all-off one, so every
	// handler below can read it without a nil check; cmd/agentd always gives it a real, persisted one).
	Policy *approval.Policy
}

const maxBody = 1 << 20

// Handler returns the routed, authenticated handler.
func (s *Server) Handler() http.Handler {
	if s.Heartbeat <= 0 {
		s.Heartbeat = 15 * time.Second
	}
	if s.Log == nil {
		s.Log = slog.Default()
	}
	if s.Policy == nil {
		s.Policy = approval.NewPolicy("")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sessions", s.sessions)
	mux.HandleFunc("GET /api/info", s.info)
	mux.HandleFunc("GET /api/update-check", s.updateCheck)
	mux.HandleFunc("POST /api/prompt", s.prompt)
	mux.HandleFunc("POST /api/permission-response", s.permissionResponse)
	mux.HandleFunc("POST /api/question-response", s.questionResponse)
	mux.HandleFunc("POST /api/interrupt", s.interrupt)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/messages", s.messages)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/debug/thread/{id}", s.debugThread)
	mux.HandleFunc("GET /api/debug/status/{id}", s.debugStatus)
	mux.HandleFunc("GET /api/sessions/{id}/history", s.history)
	mux.HandleFunc("GET /api/sessions/{id}/agents", s.agents)
	mux.HandleFunc("GET /api/metrics", s.metrics)
	mux.HandleFunc("POST /api/codex/ensure-app-server", s.codexAppServer)
	mux.HandleFunc("GET /api/policy", s.policyGet)
	mux.HandleFunc("PUT /api/policy", s.policyPut)
	mux.HandleFunc("POST /api/sessions/{id}/policy", s.sessionPolicy)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "Not found") })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeError(w, http.StatusNotFound, "Not found") })

	var h http.Handler = mux
	h = s.guard(h)
	h = s.auth(h)
	if s.AllowCORS {
		h = cors(h)
	}
	return s.logRequests(h)
}

// --- middleware ---

type bodyKey struct{}

// requestBody is the parsed JSON body of a POST, read once by the guard.
type requestBody struct {
	fields map[string]any
}

func (b requestBody) str(key string) string {
	v, ok := b.fields[key].(string)
	if !ok {
		return ""
	}
	return v
}

func (b requestBody) flag(key string) bool {
	v, _ := b.fields[key].(bool)
	return v
}

func body(r *http.Request) requestBody {
	b, _ := r.Context().Value(bodyKey{}).(requestBody)
	return b
}

// auth checks the token on every /api route: "Authorization: Bearer <token>", or "?token=" for older
// clients. The comparison is constant-time.
func (s *Server) auth(next http.Handler) http.Handler {
	want := []byte(s.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		got := ""
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			got = strings.TrimSpace(h[len("Bearer "):])
		} else {
			got = r.URL.Query().Get("token")
		}
		if len(want) == 0 || subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			s.Log.Warn("authentication failed", "remote", r.RemoteAddr, "path", r.URL.Path)
			writeCodedError(w, http.StatusUnauthorized, "auth_failed", "Unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// guard reads POST bodies and rejects provider names the API does not know (even-terminal's shared
// pre-route check). Names that are accepted but not served yet (codex) pass; each route answers them.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		var b requestBody
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
			if err != nil {
				writeError(w, http.StatusBadRequest, "Could not read the request body")
				return
			}
			if len(data) > maxBody {
				writeError(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return
			}
			if len(bytes.TrimSpace(data)) > 0 {
				if err := json.Unmarshal(data, &b.fields); err != nil {
					writeError(w, http.StatusBadRequest, "Invalid JSON body")
					return
				}
			}
			r = r.WithContext(context.WithValue(r.Context(), bodyKey{}, b))
		}
		for _, name := range []string{r.URL.Query().Get("provider"), b.str("provider")} {
			var unknown provider.UnknownError
			if err := s.Registry.Check(name); errors.As(err, &unknown) {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush and SetWriteDeadline.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if s.LogRequests {
			s.Log.Info("request", "method", r.Method, "url", RedactURL(r.URL), "status", sw.code, "ms", time.Since(start).Milliseconds())
		}
	})
}

// RedactURL hides a ?token= value: tokens must never reach a log.
func RedactURL(u *url.URL) string {
	q := u.Query()
	if !q.Has("token") {
		return u.RequestURI()
	}
	q.Set("token", "REDACTED")
	c := *u
	c.RawQuery = q.Encode()
	return c.RequestURI()
}

// --- responses ---

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		code, b = http.StatusInternalServerError, []byte(`{"error":"encoding failed"}`)
	}
	writeRaw(w, code, b)
}

func writeRaw(w http.ResponseWriter, code int, b []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// writeError is the {"error":"text"} shape most routes use.
func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// writeCodedError is the {"error":{"code","message"}} shape of authentication and /info failures.
func writeCodedError(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"code": errCode, "message": msg}})
}

// writeProviderError maps adapter errors onto status codes.
func writeProviderError(w http.ResponseWriter, err error) {
	var unsupported provider.UnsupportedError
	var unknown provider.UnknownError
	var badRequest provider.RequestError
	var conflict provider.ConflictError
	var stale provider.StaleError
	switch {
	case errors.As(err, &badRequest):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "session_live"})
	case errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "request_not_pending"})
	case errors.Is(err, provider.ErrNotFound):
		writeError(w, http.StatusNotFound, "Session not found")
	case errors.Is(err, provider.ErrSessionLive):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "session_live"})
	case errors.Is(err, provider.ErrNotImplemented):
		writeError(w, http.StatusNotImplemented, err.Error())
	case errors.As(err, &unsupported):
		writeError(w, http.StatusNotImplemented, err.Error())
	case errors.As(err, &unknown):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
