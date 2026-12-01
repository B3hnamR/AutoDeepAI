package logx

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"
	"testing"
)

func TestSetupAndStructuredHelpers(t *testing.T) {
	// Save and restore the global logger and stdlib log to avoid affecting later in-process tests.
	prevOutput := log.Writer()
	prevFlags := log.Flags()
	mu.RLock()
	prevLogger := logger
	mu.RUnlock()
	t.Cleanup(func() {
		mu.Lock()
		logger = prevLogger
		mu.Unlock()
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	var buf bytes.Buffer
	Setup(&buf)

	Info("hello info", "k", "v")
	Warn("hello warn", "n", 7)
	Error("hello err", "ok", false)
	log.Printf("legacy line %d", 42)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 JSONL lines, got %d:\n%s", len(lines), buf.String())
	}

	want := []struct {
		level string
		msg   string
		key   string
	}{
		{"INFO", "hello info", "k"},
		{"WARN", "hello warn", "n"},
		{"ERROR", "hello err", "ok"},
		{"INFO", "legacy line 42", ""},
	}
	for i, w := range want {
		var rec map[string]any
		if err := json.Unmarshal([]byte(lines[i]), &rec); err != nil {
			t.Fatalf("line %d is not valid JSON (%q): %v", i, lines[i], err)
		}
		if rec["level"] != w.level {
			t.Errorf("line %d level = %v, want %s", i, rec["level"], w.level)
		}
		if rec["msg"] != w.msg {
			t.Errorf("line %d msg = %v, want %q", i, rec["msg"], w.msg)
		}
		if w.key != "" {
			if _, ok := rec[w.key]; !ok {
				t.Errorf("line %d missing field %q: %v", i, w.key, rec)
			}
		}
	}
}

func TestLineWriterMultiLineAndFallback(t *testing.T) {
	// Multi-line writes split into separate JSONL entries and skip blank lines.
	var buf bytes.Buffer
	prevOutput := log.Writer()
	prevFlags := log.Flags()
	mu.RLock()
	prevLogger := logger
	mu.RUnlock()
	t.Cleanup(func() {
		mu.Lock()
		logger = prevLogger
		mu.Unlock()
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	Setup(&buf)
	lw := &lineWriter{logger: get(), fallback: &buf}
	n, err := lw.Write([]byte("\r\n"))
	if err != nil || n != 2 {
		t.Fatalf("blank Write = (%d, %v)", n, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("a blank line should produce no log, got %q", buf.String())
	}

	raw := []byte("first\n\nsecond\r\n")
	n, err = lw.Write(raw)
	if err != nil || n != len(raw) {
		t.Fatalf("multi-line Write = (%d, %v)", n, err)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("multi-line write wants 2 JSONL entries, got %d:\n%s", len(lines), buf.String())
	}

	// A nil logger falls back to raw writing.
	var fb bytes.Buffer
	lwNil := &lineWriter{logger: nil, fallback: &fb}
	if _, err := lwNil.Write([]byte("raw")); err != nil {
		t.Fatalf("fallback Write: %v", err)
	}
	if fb.String() != "raw" {
		t.Fatalf("fallback output = %q, want raw", fb.String())
	}
}

func TestGetFallbackBeforeSetup(t *testing.T) {
	mu.Lock()
	prev := logger
	logger = nil
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		logger = prev
		mu.Unlock()
	})
	if get() == nil {
		t.Fatal("before setup get() should fall back to slog.Default(), not nil")
	}
}
