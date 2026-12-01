package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"autodeepai/internal/core/store"
	"autodeepai/internal/upstream/deepai"
)

// TestMain pins the machine fingerprint: MachineID carries a sync.Once and must be set before any Client is constructed,
// otherwise it would actually spawn powershell to read SMBIOS on Windows.
func TestMain(m *testing.M) {
	os.Setenv("DEEPAI_MACHINE_ID", "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	os.Exit(m.Run())
}

// upstream is a fake upstream drivable from tests.
type upstream struct {
	srv *httptest.Server

	// mu guards requests: check-ins / concurrent probes hit it simultaneously.
	mu       sync.Mutex
	requests []recordedRequest
}

type recordedRequest struct {
	Path    string
	Header  http.Header
	Payload map[string]any
	Body    []byte
}

func (u *upstream) last(t *testing.T) recordedRequest {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.requests) == 0 {
		t.Fatal("the upstream received no requests")
	}
	return u.requests[len(u.requests)-1]
}

// newUpstream starts the fake upstream; the handler is responsible for writing responses.
func newUpstream(t *testing.T, handler http.HandlerFunc) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		u.mu.Lock()
		u.requests = append(u.requests, recordedRequest{
			Path: r.URL.Path, Header: r.Header.Clone(), Payload: payload, Body: raw,
		})
		u.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// newTestServer builds a gateway pointed at the fake upstream, with one account and one key.
func newTestServer(t *testing.T, u *upstream) (*Server, string) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	st.UpsertAccount(&deepai.Account{
		ID: "acc-1", Name: "test", APIKey: "upstream-key", Enabled: true, Status: "ok",
	})
	if err := st.Save(); err != nil {
		t.Fatalf("save state: %v", err)
	}
	key := st.AddKey("test", "").Key

	s := New(st)
	if u != nil {
		s.Up.Origin = u.srv.URL
	}
	return s, key
}

// do sends one request to the gateway and returns the response recorder.
func do(t *testing.T, s *Server, method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "127.0.0.1:34567" // treated as a local origin
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// sseEvents parses an SSE response body into a sequence of (event, data).
func sseEvents(t *testing.T, raw string) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "":
			if cur.Event != "" || cur.Data != "" {
				out = append(out, cur)
				cur = sseEvent{}
			}
		case strings.HasPrefix(line, "event:"):
			cur.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			cur.Data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
	if cur.Event != "" || cur.Data != "" {
		out = append(out, cur)
	}
	return out
}

type sseEvent struct {
	Event string
	Data  string
}

func (e sseEvent) JSON(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(e.Data), &m); err != nil {
		t.Fatalf("the data of event %q is not JSON: %v\n%s", e.Event, err, e.Data)
	}
	return m
}

// eventNames extracts the sequence of event names.
func eventNames(events []sseEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Event
	}
	return out
}

func decodeJSON[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("response is not valid JSON: %v\n%s", err, raw)
	}
	return v
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(v); err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	return b.String()
}
