package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// server is one opencode V2 server agentd talks to (docs/protocols/opencode.md §2): the user's shared
// service, found through its registration file, or agentd's own private server.
type server struct {
	url      string // http://127.0.0.1:49374, no trailing slash
	password string
	pid      int
	version  string
	own      bool
	hc       *http.Client
}

// key names a server instance: a restarted service is another server.
func (s *server) key() string { return fmt.Sprintf("%s#%d", s.url, s.pid) }

const (
	callTimeout = 15 * time.Second
	errBodyMax  = 4 << 10
	userName    = "opencode" // Basic auth user, always this in V2 (§2)
)

// apiError is an error answer of the server: {"_tag":"…Error","message":"…"} with its status (§5).
type apiError struct {
	Status  int
	Tag     string
	Message string
}

func (e *apiError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Tag != "" {
		return fmt.Sprintf("opencode: %s (%s, HTTP %d)", msg, e.Tag, e.Status)
	}
	return fmt.Sprintf("opencode: %s (HTTP %d)", msg, e.Status)
}

func hasStatus(err error, code int) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == code
}

func (s *server) request(ctx context.Context, method, path string, query url.Values, body any) (*http.Request, error) {
	u := s.url + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.password != "" {
		req.SetBasicAuth(userName, s.password)
	}
	return req, nil
}

// do sends one JSON call and decodes a 2xx answer into out (when not nil and the answer has a body).
func (s *server) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := s.request(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	resp, err := s.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return readError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyMax))
	e := &apiError{Status: resp.StatusCode}
	var v struct {
		Tag     string `json:"_tag"`
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &v) == nil {
		e.Tag, e.Message = v.Tag, v.Message
	} else {
		e.Message = strings.TrimSpace(string(b))
	}
	return e
}

// stream opens an SSE endpoint. The caller closes the body; ctx bounds the whole stream.
func (s *server) stream(ctx context.Context, path string, query url.Values) (io.ReadCloser, error) {
	req, err := s.request(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := s.hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp.Body, nil
}

// sseFrame is one server-sent event: its id: and event: fields and its data: lines joined by "\n".
type sseFrame struct {
	id, event string
	data      []byte
}

// readSSE calls fn for every frame until fn returns false or the stream ends. Comments (": heartbeat")
// are skipped. Lines can be long (a tool's whole output), so the line limit is generous.
func readSSE(r io.Reader, fn func(sseFrame) bool) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	var f sseFrame
	var data [][]byte
	flush := func() bool {
		if len(data) == 0 {
			f = sseFrame{}
			return true
		}
		f.data = bytes.Join(data, []byte("\n"))
		ok := fn(f)
		f, data = sseFrame{}, nil
		return ok
	}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if !flush() {
				return nil
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "data":
			data = append(data, append([]byte(nil), value...))
		case "event":
			f.event = string(value)
		case "id":
			f.id = string(value)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	flush()
	return nil
}

// envelope is an opencode event (§4b): {id, created, type, data, location?, durable?}. The durable log's
// one-time marker log.synced has aggregateID and seq at the top level instead of data.
type envelope struct {
	ID      string          `json:"id"`
	Created int64           `json:"created"` // epoch ms
	Type    string          `json:"type"`
	Data    json.RawMessage `json:"data"`
	Durable *struct {
		AggregateID string `json:"aggregateID"`
		Seq         int64  `json:"seq"`
	} `json:"durable"`
	AggregateID string `json:"aggregateID"`
	Seq         *int64 `json:"seq"`
}

// decodeFrame reads an event from a frame. The framing of the durable log is not known (§4a: generated
// by a library outside opencode's repository), so both shapes are taken: the whole envelope as data, or
// the type in the event: field and only the payload as data; the sequence then comes from the id: field.
func decodeFrame(f sseFrame) (envelope, bool) {
	var e envelope
	if json.Unmarshal(f.data, &e) != nil {
		return e, false
	}
	if e.Type == "" {
		if f.event == "" || f.event == "message" {
			return e, false
		}
		e = envelope{Type: f.event, Data: json.RawMessage(f.data)}
		var marker struct {
			AggregateID string `json:"aggregateID"`
			Seq         *int64 `json:"seq"`
		}
		if json.Unmarshal(f.data, &marker) == nil {
			e.AggregateID, e.Seq = marker.AggregateID, marker.Seq
		}
	}
	if e.Durable == nil && f.id != "" && e.Type != "log.synced" {
		var seq int64
		if _, err := fmt.Sscan(f.id, &seq); err == nil {
			e.Durable = &struct {
				AggregateID string `json:"aggregateID"`
				Seq         int64  `json:"seq"`
			}{Seq: seq}
		}
	}
	return e, true
}

// seq is the event's durable sequence number; ok is false when it has none. Numbers start at 0 (an
// aggregate's first event, opencode packages/core/src/bus.ts: latest+1 from -1).
func (e envelope) seq() (int64, bool) {
	if e.Durable != nil {
		return e.Durable.Seq, true
	}
	return 0, false
}

// --- API shapes (§3, §6, §7; from the OpenAPI document, not captured) ---

// sessionInfo is Session.Info. Times are epoch milliseconds.
type sessionInfo struct {
	ID       string `json:"id"`
	ParentID string `json:"parentID"`
	Title    string `json:"title"`
	Agent    string `json:"agent"`
	Model    *struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Time struct {
		Created  int64 `json:"created"`
		Updated  int64 `json:"updated"`
		Busy     int64 `json:"busy"`
		Idle     int64 `json:"idle"`
		Archived int64 `json:"archived"`
	} `json:"time"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Subpath string `json:"subpath"`
}

type permRequest struct {
	ID        string         `json:"id"`
	SessionID string         `json:"sessionID"`
	Action    string         `json:"action"`
	Resources []string       `json:"resources"`
	Save      []string       `json:"save"`
	Metadata  map[string]any `json:"metadata"`
	Source    *struct {
		Type      string `json:"type"`
		MessageID string `json:"messageID"`
		ID        string `json:"id"`
	} `json:"source"`
	Message string `json:"message"`
}

type formField struct {
	Key         string `json:"key"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Custom      bool   `json:"custom"`
	Options     []struct {
		Value       any    `json:"value"`
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

type form struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionID"`
	Title     string `json:"title"`
	Metadata  struct {
		Kind string `json:"kind"`
		Tool *struct {
			MessageID string `json:"messageID"`
			ID        string `json:"id"`
		} `json:"tool"`
	} `json:"metadata"`
	Fields []formField `json:"fields"`
}

// info is GET /api/info.
type info struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

func (s *server) info(ctx context.Context) (info, error) {
	var v info
	err := s.do(ctx, http.MethodGet, "/api/info", nil, nil, &v)
	return v, err
}

func (s *server) session(ctx context.Context, id string) (sessionInfo, error) {
	var v struct {
		Data sessionInfo `json:"data"`
	}
	err := s.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id), nil, nil, &v)
	return v.Data, err
}

// active is GET /api/session/active: the sessions whose execution this server runs (§3).
func (s *server) active(ctx context.Context) (map[string]bool, error) {
	var v struct {
		Data map[string]struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := s.do(ctx, http.MethodGet, "/api/session/active", nil, nil, &v); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for id := range v.Data {
		out[id] = true
	}
	return out, nil
}

func (s *server) permissions(ctx context.Context, id string) ([]permRequest, error) {
	var v struct {
		Data []permRequest `json:"data"`
	}
	err := s.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id)+"/permission", nil, nil, &v)
	return v.Data, err
}

func (s *server) forms(ctx context.Context, id string) ([]form, error) {
	var v struct {
		Data []form `json:"data"`
	}
	err := s.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id)+"/form", nil, nil, &v)
	return v.Data, err
}

// messages returns up to limit messages, newest first, raw.
func (s *server) messages(ctx context.Context, id string, limit int) ([]json.RawMessage, error) {
	var v struct {
		Data []json.RawMessage `json:"data"`
	}
	q := url.Values{"order": {"desc"}, "limit": {fmt.Sprint(limit)}}
	err := s.do(ctx, http.MethodGet, "/api/session/"+url.PathEscape(id)+"/message", q, nil, &v)
	return v.Data, err
}

// sessionPath is /api/session/<id>/<rest...>, each part escaped.
func sessionPath(id string, rest ...string) string {
	p := "/api/session/" + url.PathEscape(id)
	for _, r := range rest {
		p += "/" + url.PathEscape(r)
	}
	return p
}
