package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/upstream/deepai"
)

// handleTranscriptions implements the OpenAI /v1/audio/transcriptions endpoint.
//
// The upstream only accepts audio/webm and audio/mp4 under the field name voiceRecording;
// this keeps the client's original bytes and MIME and only remaps the field.
func (s *Server) handleTranscriptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	start := time.Now()

	r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "multipart parse failed: "+err.Error(), "invalid_request_error")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "missing file field", "invalid_request_error")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 8<<20+1))
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "failed to read audio: "+err.Error(), "invalid_request_error")
		return
	}
	if len(data) > 8<<20 {
		httpx.WriteErr(w, http.StatusRequestEntityTooLarge, "audio exceeds 8 MB", "invalid_request_error")
		return
	}

	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "audio/webm"
	}
	// The upstream only recognizes the plain MIME prefix; strip codecs parameters.
	if idx := strings.IndexByte(contentType, ';'); idx > 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}

	mode := strings.TrimSpace(r.FormValue("response_format"))
	key := extractKey(r)

	acct := s.nextAccount(r)
	if acct == nil {
		httpx.WriteErr(w, http.StatusServiceUnavailable, "no account available", "invalid_request_error")
		return
	}
	ctx, cancel := httpx.ContextWithTimeout(r, 60*time.Second)
	text, err := s.clientFor(acct).Transcribe(ctx, acct, header.Filename, contentType, data)
	cancel()
	rl := s.newReqLog(key, acct, "whisper-1", "audio", false, start, len(data)).withClient(r)
	if err != nil {
		s.Pool.MarkFailure(acct.ID, err)
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	s.Pool.MarkResult(acct.ID, true, "")
	rl.done(len(text), gateway.Usage{}, nil)

	if mode == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(text))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"text": text})
}

// handleWebSearch proxies the upstream web search capability.
func (s *Server) handleWebSearch(w http.ResponseWriter, r *http.Request) {
	s.proxyExtension(w, r, deepai.PathWebSearch)
}

// handleFindService proxies the upstream service recommendation capability.
func (s *Server) handleFindService(w http.ResponseWriter, r *http.Request) {
	s.proxyExtension(w, r, deepai.PathFindService)
}

func (s *Server) proxyExtension(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	start := time.Now()
	key := extractKey(r)
	endpoint := strings.TrimPrefix(path, "/")
	body, err := httpx.ReadBodyWithLimit(w, r)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpx.WriteErr(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error")
		} else {
			httpx.WriteErr(w, http.StatusBadRequest, "failed to read request body: "+err.Error(), "invalid_request_error")
		}
		return
	}
	if !json.Valid(body) {
		httpx.WriteErr(w, http.StatusBadRequest, "request body must be valid JSON", "invalid_request_error")
		return
	}

	acct := s.nextAccount(r)
	if acct == nil {
		httpx.WriteErr(w, http.StatusServiceUnavailable, "no account available", "invalid_request_error")
		return
	}
	ctx, cancel := httpx.ContextWithTimeout(r, 60*time.Second)
	defer cancel()

	var raw []byte
	switch path {
	case deepai.PathWebSearch:
		raw, err = s.clientFor(acct).WebSearch(ctx, acct, body)
	case deepai.PathFindService:
		raw, err = s.clientFor(acct).FindService(ctx, acct, body)
	default:
		err = io.ErrUnexpectedEOF
	}
	rl := s.newReqLog(key, acct, "-", endpoint, false, start, len(body)).withClient(r)
	if err != nil {
		s.Pool.MarkFailure(acct.ID, err)
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	s.Pool.MarkResult(acct.ID, true, "")
	rl.done(len(raw), gateway.Usage{}, nil)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, bytes.NewReader(raw))
}

// theosCacheTTL is the snapshot cache duration for /v1/theos.
//
// /theos is also the check-in channel: high-frequency polling from dashboards / scripts keeps
// burning the upstream's daily-limited "restart check-in" quota (403 check_in_refused). Cache is served within 10 minutes;
// pass ?force=1 to force a refresh.
const theosCacheTTL = 10 * time.Minute

// handleTheos returns the current account's Theos quota (cached for 10 minutes).
func (s *Server) handleTheos(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	key := extractKey(r)
	acct := s.nextAccount(r)
	if acct == nil {
		httpx.WriteErr(w, http.StatusServiceUnavailable, "no account available", "invalid_request_error")
		return
	}
	force := r.URL.Query().Get("force") == "1"
	if !force && acct.Theos != nil && acct.Theos.CheckedAt > 0 &&
		time.Since(time.Unix(acct.Theos.CheckedAt, 0)) < theosCacheTTL {
		rl := s.newReqLog(key, acct, "-", "theos", false, start, 0).withClient(r)
		rl.done(0, gateway.Usage{}, nil)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"account":  acct.ID,
			"username": acct.Username,
			"theos":    acct.Theos,
			"cached":   true,
		})
		return
	}
	ctx, cancel := httpx.ContextWithTimeout(r, 30*time.Second)
	defer cancel()
	al, err := s.clientFor(acct).Theos(ctx, acct)
	rl := s.newReqLog(key, acct, "-", "theos", false, start, 0).withClient(r)
	if err != nil {
		s.Pool.MarkFailure(acct.ID, err)
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	s.Pool.SetAllowance(acct.ID, al, nil)
	rl.done(0, gateway.Usage{}, nil)
	s.persist()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"account":  acct.ID,
		"username": acct.Username,
		"theos":    al,
	})
}

// handleUsage returns the current account's subscription / usage summary.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	key := extractKey(r)
	acct := s.nextAccount(r)
	if acct == nil {
		httpx.WriteErr(w, http.StatusServiceUnavailable, "no account available", "invalid_request_error")
		return
	}
	ctx, cancel := httpx.ContextWithTimeout(r, 30*time.Second)
	defer cancel()
	usage, err := s.clientFor(acct).UsageSummary(ctx, acct)
	rl := s.newReqLog(key, acct, "-", "usage", false, start, 0).withClient(r)
	if err != nil {
		s.Pool.MarkFailure(acct.ID, err)
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	s.Pool.MarkResult(acct.ID, true, "")
	rl.done(0, gateway.Usage{}, nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"account":  acct.ID,
		"username": acct.Username,
		"usage":    usage,
	})
}
