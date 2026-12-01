package sse

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// collect runs Decode once and collects the events.
func collect(t *testing.T, stream string) []Event {
	t.Helper()
	var got []Event
	if err := Decode(strings.NewReader(stream), func(ev Event) error {
		got = append(got, ev)
		return nil
	}); err != nil {
		t.Fatalf("Decode returned error: %v", err)
	}
	return got
}

func TestDecodeBasic(t *testing.T) {
	got := collect(t, "data: {\"a\":1}\n\ndata: {\"b\":2}\n\n")
	if len(got) != 2 {
		t.Fatalf("event count = %d, expected 2", len(got))
	}
	if got[0].Data != `{"a":1}` || got[1].Data != `{"b":2}` {
		t.Fatalf("data parse error: %#v", got)
	}
}

func TestDecodeCRLF(t *testing.T) {
	// Windows upstreams (or proxies) may use CRLF; per spec CR is not part of the data.
	// Note: this guarantee comes from bufio.ScanLines (which itself strips \r from \r\n);
	// the TrimSuffix in Decode is only a defensive second layer.
	got := collect(t, "event: ping\r\ndata: hello\r\n\r\n")
	if len(got) != 1 {
		t.Fatalf("event count = %d, expected 1", len(got))
	}
	if got[0].Event != "ping" || got[0].Data != "hello" {
		t.Fatalf("CRLF parse error: %#v", got[0])
	}
}

func TestDecodeMultiLineDataJoinedWithCR(t *testing.T) {
	// Spec: multiple data lines of one event are joined with "\n".
	got := collect(t, "data: line1\ndata: line2\ndata: line3\n\n")
	if len(got) != 1 {
		t.Fatalf("event count = %d, expected 1", len(got))
	}
	if got[0].Data != "line1\nline2\nline3" {
		t.Fatalf("multi-line data join error: %q", got[0].Data)
	}
}

func TestDecodeSkipsComments(t *testing.T) {
	got := collect(t, ": keep-alive\n\n: another\ndata: x\n\n")
	if len(got) != 1 {
		t.Fatalf("event count = %d, expected 1 (comments must not produce events)", len(got))
	}
	if got[0].Data != "x" {
		t.Fatalf("data = %q, expected x", got[0].Data)
	}
}

func TestDecodeTrailingEventWithoutBlankLine(t *testing.T) {
	// A truncated stream should still emit the final event rather than dropping it.
	got := collect(t, "data: tail")
	if len(got) != 1 || got[0].Data != "tail" {
		t.Fatalf("trailing event lost: %#v", got)
	}
}

func TestDecodeValueWithColonAndSpaces(t *testing.T) {
	// Split on the first colon only, and strip exactly one leading space.
	got := collect(t, "data:  {\"u\":\"http://x/y\"}\n\n")
	if len(got) != 1 {
		t.Fatalf("event count = %d", len(got))
	}
	if got[0].Data != ` {"u":"http://x/y"}` {
		t.Fatalf("data = %q", got[0].Data)
	}
}

func TestDecodeIDAndEvent(t *testing.T) {
	got := collect(t, "id: 7\nevent: content_block_delta\ndata: {}\n\n")
	if len(got) != 1 {
		t.Fatalf("event count = %d", len(got))
	}
	if got[0].ID != "7" || got[0].Event != "content_block_delta" {
		t.Fatalf("id/event parse error: %#v", got[0])
	}
}

func TestDecodeEmptyStream(t *testing.T) {
	if got := collect(t, ""); len(got) != 0 {
		t.Fatalf("empty stream should yield 0 events, got %d", len(got))
	}
	if got := collect(t, "\n\n\n"); len(got) != 0 {
		t.Fatalf("only blank lines should yield 0 events, got %d", len(got))
	}
}

func TestDecodeCallbackErrorStops(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	err := Decode(strings.NewReader("data: a\n\ndata: b\n\n"), func(Event) error {
		calls++
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("callback error should be returned as-is, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("callback should be called exactly once, got %d", calls)
	}
}

func TestSSEWriteReadRoundTrip(t *testing.T) {
	var b strings.Builder
	if err := WriteData(&b, []byte(`{"x":1}`)); err != nil {
		t.Fatalf("WriteSSE: %v", err)
	}
	if err := WriteEvent(&b, "message_stop", []byte(`{}`)); err != nil {
		t.Fatalf("WriteEvent: %v", err)
	}

	got := collect(t, b.String())
	if len(got) != 2 {
		t.Fatalf("event count = %d, expected 2 (output: %q)", len(got), b.String())
	}
	if got[0].Data != `{"x":1}` {
		t.Fatalf("data = %q", got[0].Data)
	}
	if got[1].Event != "message_stop" || got[1].Data != `{}` {
		t.Fatalf("event field parse error: %#v", got[1])
	}
}

func TestDecodeLargePayload(t *testing.T) {
	// A single upstream event can be large (long tool-call arguments); the default 64KB Scanner buffer would blow up.
	big := strings.Repeat("x", 200*1024)
	var got []Event
	err := Decode(strings.NewReader("data: "+big+"\n\n"), func(ev Event) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("large event parse failed: %v", err)
	}
	if len(got) != 1 || len(got[0].Data) != len(big) {
		t.Fatalf("large event truncated: got len=%d want=%d", len(got), len(big))
	}
}

// Ensure io.Reader interface semantics are covered: chunked reads must not affect parsing.
func TestDecodeChunkedReader(t *testing.T) {
	r := &chunkReader{data: []byte("data: hello\ndata: world\n\n"), chunk: 3}
	var got []Event
	if err := Decode(r, func(ev Event) error {
		got = append(got, ev)
		return nil
	}); err != nil {
		t.Fatalf("chunked read failed: %v", err)
	}
	if len(got) != 1 || got[0].Data != "hello\nworld" {
		t.Fatalf("chunked parse error: %#v", got)
	}
}

// chunkReader emits at most chunk bytes per read, simulating network fragmentation.
type chunkReader struct {
	data  []byte
	chunk int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := r.chunk
	if n > len(r.data) {
		n = len(r.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// Moved from internal/deepai: the write side also belongs to the sse package.

func TestWriteSSEFormatAndErrors(t *testing.T) {
	var buf strings.Builder
	if err := WriteData(&buf, []byte(`{"a":1}`)); err != nil {
		t.Fatalf("WriteSSE: %v", err)
	}
	if got := buf.String(); got != "data: {\"a\":1}\n\n" {
		t.Fatalf("WriteSSE output = %q", got)
	}

	// Three write segments ("data: " 6 bytes / payload 7 bytes / "\n\n" 2 bytes);
	// a failure in any segment must surface to the caller (otherwise the stream is silently truncated).
	for _, budget := range []int{0, 6, 13} {
		if err := WriteData(&errWriter{budget: budget}, []byte(`{"a":1}`)); err == nil {
			t.Fatalf("should error when the write budget of %d bytes runs out", budget)
		}
	}
}

func TestWriteSSEEventFormatAndErrors(t *testing.T) {
	var buf strings.Builder
	if err := WriteEvent(&buf, "content_block_delta", []byte(`{"x":1}`)); err != nil {
		t.Fatalf("WriteSSEEvent: %v", err)
	}
	want := "event: content_block_delta\ndata: {\"x\":1}\n\n"
	if got := buf.String(); got != want {
		t.Fatalf("WriteSSEEvent output = %q, expected %q", got, want)
	}

	// An empty event name writes no event line (OpenAI-compatible endpoint shape).
	buf.Reset()
	if err := WriteEvent(&buf, "", []byte(`[DONE]`)); err != nil {
		t.Fatalf("WriteSSEEvent: %v", err)
	}
	if got := buf.String(); got != "data: [DONE]\n\n" {
		t.Fatalf("empty event output = %q", got)
	}

	// "event: e\n" 9 + "data: " 6 + payload 7 + "\n\n" 2 = 24 bytes.
	for _, budget := range []int{0, 5, 9, 15, 22} {
		if err := WriteEvent(&errWriter{budget: budget}, "e", []byte(`{"x":1}`)); err == nil {
			t.Fatalf("should error when the write budget of %d bytes runs out", budget)
		}
	}
}

// Moved from internal/deepai: test fixture for SSE write-error branches.
// errWriter returns an error once its cumulative write budget is exhausted, covering the SSE write-error branches.
type errWriter struct{ budget int }

func (w *errWriter) Write(p []byte) (int, error) {
	if w.budget <= 0 {
		return 0, errors.New("write failed")
	}
	if len(p) > w.budget {
		n := w.budget
		w.budget = 0
		return n, errors.New("write failed")
	}
	w.budget -= len(p)
	return len(p), nil
}
