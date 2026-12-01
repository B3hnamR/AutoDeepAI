// Package sse provides Server-Sent Events encoding and decoding.
//
// Why a separate package: the gateway has two **deliberately different** read modes, previously duplicated —
//
//	Decode   spec-level: joins an event's multiple data lines with newlines before dispatching
//	         (used by cmd/probe, which only cares about the final payload);
//	internal/server.readSSELines   line-level: receives each line verbatim, for "pass-through" use
//	                               (comment frames, event: names, and upstream extension fields must be forwarded as-is).
//
// The two implementations drifted independently and fixing one easily missed the other (e.g. buffer limits, comment frames).
// Now both modes live here and callers choose explicitly; the write side also has a single copy.
package sse

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// Event is one SSE event (the product of spec-level parsing).
type Event struct {
	ID    string
	Event string
	Data  string
}

// Decode parses an event stream per the SSE spec.
//
// The upstream may send multiple data lines in one event; the spec requires joining them with "\n" before dispatch.
func Decode(r io.Reader, fn func(Event) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var (
		id, event string
		data      []string
		hasData   bool
	)
	dispatch := func() error {
		if !hasData && event == "" && id == "" {
			return nil
		}
		ev := Event{ID: id, Event: event, Data: strings.Join(data, "\n")}
		id, event, data, hasData = "", "", nil, false
		return fn(ev)
	}

	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment / heartbeat
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "event":
			event = value
		case "data":
			data = append(data, value)
			hasData = true
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return dispatch()
}

// Lines reads SSE line by line (no spec-level merging).
//
// Deliberately not reusing deepai.ReadSSE: that implementation merges multi-line data per the SSE spec before dispatch,
// losing the raw form of comment frames and event: lines, which the gateway's pass-through path needs.
func Lines(body io.Reader, fn func(line string) bool) error {
	br := bufio.NewReaderSize(body, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			if !fn(line) {
				return nil
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// WriteData writes one SSE data event.
func WriteData(w io.Writer, payload []byte) error {
	if _, err := w.Write([]byte("data: ")); err != nil {
		return err
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	_, err := w.Write([]byte("\n\n"))
	return err
}

// WriteEvent writes an SSE event with an event name (used by Anthropic / Responses).
func WriteEvent(w io.Writer, event string, payload []byte) error {
	if event != "" {
		if _, err := io.WriteString(w, "event: "+event+"\n"); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "data: "); err != nil {
		return err
	}
	if _, err := w.Write(payload); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n\n")
	return err
}
