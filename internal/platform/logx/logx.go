// Package logx unifies gateway logs into "one JSON object per line".
//
// Background: what troubleshooting really needs are greppable / jq-able fields (request_id / account /
// model / latency), while `log.Printf` free text only works via regex. Two things here:
//
//  1. Setup takes over stdlib log output as JSON lines — the existing 50+ log.Printf
//     calls become structured logs without changes (msg keeps the original), no per-site rewrite;
//  2. Info/Warn/Error let new code write records with fields directly.
//
// Deliberately no third-party log library: stdlib log/slog suffices and fits the "zero dependency" goal.
package logx

import (
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
)

var (
	mu     sync.RWMutex
	logger *slog.Logger
)

// Setup initializes global logging: JSON to w (nil uses stderr).
//
// Must be called once before any log output (the first line of main).
func Setup(w io.Writer) {
	if w == nil {
		w = os.Stderr
	}
	mu.Lock()
	logger = slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
	l := logger
	mu.Unlock()

	log.SetFlags(0)
	log.SetOutput(&lineWriter{logger: l, fallback: w})
}

// get returns the configured logger; falls back to the default before Setup.
func get() *slog.Logger {
	mu.RLock()
	l := logger
	mu.RUnlock()
	if l != nil {
		return l
	}
	return slog.Default()
}

// Info / Warn / Error write a structured log with fields.
func Info(msg string, args ...any)  { get().Info(msg, args...) }
func Warn(msg string, args ...any)  { get().Warn(msg, args...) }
func Error(msg string, args ...any) { get().Error(msg, args...) }

// lineWriter wraps each stdlib log line into one JSON record.
//
// The log package may put several lines in one Write (does not happen now, but stay robust);
// lines are split and emitted separately so multiple lines never break the JSONL structure.
type lineWriter struct {
	logger   *slog.Logger
	fallback io.Writer
}

func (w *lineWriter) Write(p []byte) (int, error) {
	if w.logger == nil {
		return w.fallback.Write(p)
	}
	text := strings.TrimRight(string(p), "\r\n")
	if text == "" {
		return len(p), nil
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		// The slog JSON handler already has time/level/msg; only the original text is added.
		w.logger.Info(line)
	}
	return len(p), nil
}
