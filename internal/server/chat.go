package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/upstream/deepai"
)

// handleChatCompletions is the main entry point of /v1/chat/completions.
//
// The upstream is already an OpenAI-compatible API, so this gateway acts as a "transparent proxy with account pooling and quota governance": it rewrites model names, injects DeepAI auth headers, normalizes reasoning fields, and records usage.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteErr(w, http.StatusMethodNotAllowed, "POST only", "invalid_request_error")
		return
	}
	start := time.Now()

	payload, ok := httpx.DecodeJSONRequest[map[string]any](w, r, func(code int, msg string) {
		httpx.WriteErr(w, code, msg, "invalid_request_error")
	})
	if !ok {
		return
	}
	if msgs, ok := payload["messages"].([]any); !ok || len(msgs) == 0 {
		httpx.WriteErr(w, http.StatusBadRequest, "messages must not be empty", "invalid_request_error")
		return
	}

	model, modelOK := s.resolveModelOK(requestModelName(payload))
	if !modelOK {
		httpx.WriteErr(w, http.StatusNotFound, s.unknownModelMessage(requestModelName(payload)), "invalid_request_error")
		return
	}
	payload["model"] = model.ID
	stream, _ := payload["stream"].(bool)
	// stream=false must be sent explicitly: the upstream defaults to SSE when this field is missing,
	// while the OpenAI spec treats missing as false; the mismatch would leave non-stream requests with an unparseable
	// `data: {...}` payload.
	payload["stream"] = stream
	affinity := sessionAffinity(r, payload)
	group := s.requestGroup(r)

	body, err := json.Marshal(payload)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, "request serialization failed", "invalid_request_error")
		return
	}
	// Compact before logging so the request log records what was actually sent (openModel repeats this
	// for the paths that build their body elsewhere; it is a no-op once the body fits).
	body, fit := compactBeforeSend(body, deepai.PathChat)
	key := extractKey(r)
	promptLen := estimatePromptLen(payload)

	ctx := r.Context()
	if !stream {
		// Non-stream requests get an overall budget: MaxRetries x Retry-After could theoretically hang for 90s+.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.nonStreamBudgetOf(ctx))
		defer cancel()
	}
	resp, acct, err := s.openModel(ctx, deepai.PathChat, body, affinity, group, key, stream, s.requireQuotaFor(model.ID))
	rl := s.newReqLog(key, nil, model.ID, "chat", stream, start, promptLen).
		withHistory(payload).withOutboundBytes(len(body)).withClient(r).withAffinity(affinity)
	if fit.Changed {
		rl = rl.withCompacted()
	}
	rl.acct = acct
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	defer resp.Body.Close()

	if stream {
		s.streamChat(w, resp.Body, rl)
		return
	}

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		httpx.WriteErr(w, http.StatusBadGateway, "failed to read upstream response: "+err.Error(), "upstream_error")
		return
	}
	var out map[string]any
	if err := json.Unmarshal(rawResp, &out); err != nil {
		// The upstream occasionally returns non-JSON (HTML gateway pages, plain-text rate-limit notices, SSE frames, etc.).
		// Log the response type and the leading fragment; otherwise all we have is "not valid JSON" with nothing to go on.
		log.Printf("failed to parse upstream response: account=%s status=%d ct=%q len=%d head=%q",
			acctLabel(acct), resp.StatusCode, resp.Header.Get("Content-Type"), len(rawResp), headOf(rawResp, 160))
		rl.done(0, gateway.Usage{}, err)
		httpx.WriteErr(w, http.StatusBadGateway, "upstream response is not valid JSON", "upstream_error")
		return
	}
	transformChatResponse(out, model.ID)
	usage := gateway.ParseUsage(out["usage"])
	outLen := chatTextLen(out)

	encoded, err := json.Marshal(out)
	if err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, "response serialization failed", "server_error")
		return
	}
	rl.done(outLen, usage, nil)
	httpx.WriteRawJSON(w, http.StatusOK, encoded)
}

// transformChatResponse normalizes a non-stream response.
//
// The upstream puts the reasoning chain in `reasoning`; a copy is added under `reasoning_content` (the OpenAI-ecosystem convention, not overwriting an existing value), and model is rewritten to the public model name.
func transformChatResponse(m map[string]any, publicModel string) {
	if publicModel != "" {
		m["model"] = publicModel
	}
	choices, _ := m["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if msg, ok := cm["message"].(map[string]any); ok {
			addReasoningContent(msg)
		}
	}
}

// transformChatChunk normalizes a single streaming chunk.
func transformChatChunk(m map[string]any, publicModel string) {
	if publicModel != "" {
		m["model"] = publicModel
	}
	choices, _ := m["choices"].([]any)
	for _, c := range choices {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if d, ok := cm["delta"].(map[string]any); ok {
			addReasoningContent(d)
		}
	}
}

// addReasoningContent fills in reasoning_content when reasoning is non-empty and reasoning_content is missing.
func addReasoningContent(obj map[string]any) {
	if _, exists := obj["reasoning_content"]; exists {
		return
	}
	if v, ok := obj["reasoning"].(string); ok && v != "" {
		obj["reasoning_content"] = v
	}
}

// streamChat forwards the stream in OpenAI SSE format.
func (s *Server) streamChat(w http.ResponseWriter, body io.Reader, rl reqLog) {
	sw := newSSEWriter(w)

	var (
		usage    gateway.Usage
		outLen   int
		doneSent bool
	)

	streamErr := forEachSSEFrame(body, func(f sseFrame) bool {
		if f.Comment != "" {
			// Upstream heartbeat; passed through as-is to keep the client connection alive.
			_, _ = w.Write([]byte(f.Comment + "\n\n"))
			sw.flush()
			return true
		}
		if f.Data == "" {
			return true // event: frames are meaningless in the chat scenario
		}
		if f.Data == sseDone {
			sw.done()
			doneSent = true
			return false
		}
		if f.Object == nil {
			// Pass through unparsed data as-is to avoid breaking upstream extension events.
			_, _ = w.Write([]byte("data: " + f.Data + "\n\n"))
			sw.flush()
			return true
		}
		transformChatChunk(f.Object, rl.model)
		if u := gateway.ParseUsage(f.Object["usage"]); u.TotalTokens > 0 || u.Cost > 0 {
			usage = u
		}
		outLen += chatTextLen(f.Object)
		if raw := jsonEvent(f.Object); raw != nil {
			sw.data(raw)
		}
		return true
	})

	if streamErr != nil {
		errPayload := jsonEvent(map[string]any{
			"error": map[string]any{"message": streamErr.Error(), "type": "upstream_error"},
		})
		if errPayload != nil {
			sw.data(errPayload)
		}
	}
	if !doneSent {
		// Do not append another [DONE] when the upstream already sent one: duplicate terminator frames alarm some clients.
		sw.done()
	}
	rl.done(outLen, usage, streamErr)
}

// acctLabel returns the account identifier for logs (no secrets).
func acctLabel(a *deepai.Account) string {
	if a == nil {
		return "-"
	}
	return a.Name
}

// headOf truncates the leading fragment of a response for troubleshooting.
func headOf(raw []byte, n int) string {
	if len(raw) <= n {
		return string(raw)
	}
	return string(raw[:n]) + "…"
}
