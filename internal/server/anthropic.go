package server

import (
	"encoding/json"
	"net/http"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/upstream/deepai"
)

// --- Anthropic request model ---

// handleAnthropicMessages is the entry point for POST /v1/messages.
//
// It converts an Anthropic Messages request to OpenAI Chat Completions, calls upstream, then
// maps the result back to Anthropic's message / SSE event model (including tool_use, thinking).
func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST only")
		return
	}
	start := time.Now()

	req, ok := httpx.DecodeJSONRequest[gateway.AnthropicRequest](w, r, func(code int, msg string) {
		writeAnthropicErr(w, code, "invalid_request_error", msg)
	})
	if !ok {
		return
	}
	if len(req.Messages) == 0 {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "messages must not be empty")
		return
	}

	model, modelOK := s.resolveModelOK(req.Model)
	if !modelOK {
		writeAnthropicErr(w, http.StatusNotFound, "invalid_request_error", s.unknownModelMessage(req.Model))
		return
	}
	payload, err := gateway.AnthropicToChatPayload(&req, model.ID)
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	// Session-level affinity: use the client's value if given, otherwise derive from a stable prefix (see request.go).
	// This preserves upstream prefix cache partitioning and pins the same session to one account in scheduling.
	affinity := sessionAffinity(r, payload)
	key := extractKey(r)
	promptLen := estimatePromptLen(payload)

	rl := s.newReqLog(key, nil, model.ID, "messages", req.Stream, start, promptLen).withHistory(payload).withClient(r).withAffinity(affinity)
	if req.Stream {
		s.streamAnthropic(w, r, payload, affinity, rl)
		return
	}
	s.blockingAnthropic(w, r, payload, affinity, rl)
}

// blockingAnthropic collects the full reply and returns it in the Anthropic message structure.
func (s *Server) blockingAnthropic(w http.ResponseWriter, r *http.Request, payload map[string]any, affinity string, rl reqLog) {
	ctx, cancel := httpx.ContextWithTimeout(r, s.requestTimeout())
	defer cancel()

	out, acct, outBytes, compacted, err := s.callJSON(ctx, deepai.PathChat, payload, affinity, s.requestGroup(r), rl.apiKey(), s.requireQuotaFor(rl.model))
	if outBytes > 0 {
		rl = rl.withOutboundBytes(outBytes)
	}
	if compacted {
		rl = rl.withCompacted()
	}
	rl.acct = acct
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		writeAnthropicUpstreamErr(w, err)
		return
	}
	usage := gateway.ParseUsage(out["usage"])
	msg := gateway.ChatToAnthropicMessage(out, rl.model)
	outLen := gateway.AnthropicTextLen(msg)

	rl.done(outLen, usage, nil)
	httpx.WriteJSON(w, http.StatusOK, msg)
}

// streamAnthropic streams back using the Anthropic SSE event model.
func (s *Server) streamAnthropic(w http.ResponseWriter, r *http.Request, payload map[string]any, affinity string, rl reqLog) {
	ctx, cancel := httpx.ContextWithTimeout(r, s.requestTimeout())
	defer cancel()

	body, err := json.Marshal(payload)
	if err != nil {
		rl.doneStatus(http.StatusBadRequest, 0, gateway.Usage{}, err)
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", "request serialization failed")
		return
	}
	body, fit := compactBeforeSend(body, deepai.PathChat)
	rl = rl.withOutboundBytes(len(body))
	if fit.Changed {
		rl = rl.withCompacted()
	}
	resp, acct, err := s.openModel(ctx, deepai.PathChat, body, affinity, s.requestGroup(r), rl.apiKey(), true, s.requireQuotaFor(rl.model))
	rl.acct = acct
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		writeAnthropicUpstreamErr(w, err)
		return
	}
	defer resp.Body.Close()

	sw := newSSEWriter(w)

	msgID := "msg_" + deepai.RandomHex(12)
	send := func(event string, v any) {
		if raw := jsonEvent(v); raw != nil {
			sw.event(event, raw)
		}
	}

	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": rl.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})

	block := gateway.NewAnthropicBlockWriter(send)
	var (
		usage      gateway.Usage
		outLen     int
		stopReason = "end_turn"
		streamErr  error
	)

	streamErr = forEachChatChunk(resp.Body, func(chunk map[string]any) bool {
		if u := gateway.ParseUsage(chunk["usage"]); u.TotalTokens > 0 || u.Cost > 0 {
			usage = u
		}
		d, finish := chatChunkDelta(chunk)
		if finish != "" {
			stopReason = gateway.AnthropicStopReason(finish)
		}
		if d.Reasoning != "" {
			block.Thinking(d.Reasoning)
			outLen += len([]rune(d.Reasoning))
		}
		if d.Content != "" {
			block.Text(d.Content)
			outLen += len([]rune(d.Content))
		}
		for _, tc := range d.ToolCalls {
			block.ToolCall(tc.Index, tc.ID, tc.Name, tc.Args)
		}
		return true
	})

	if streamErr != nil {
		// On error, close only the currently open block and do not flush the tool buffer:
		// the arguments JSON may be half-received; sending it as a complete tool_use would break client parsing.
		block.Close()
		send("error", map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "api_error", "message": streamErr.Error()},
		})
		// In Anthropic's event model, error is a terminal event: message_delta /
		// message_stop must not follow. The old implementation appended a message_delta
		// (stop_reason=end_turn) after the error anyway, declaring the failed stream a normal end; clients could treat
		// half-received tool calls as success.
		rl.done(outLen, usage, streamErr)
		return
	}
	block.Finish()
	outputTokens := usage.CompletionTokens
	if outputTokens == 0 {
		outputTokens = estTokens(outLen)
	}
	usageDelta := gateway.AnthropicUsage(usage)
	usageDelta["output_tokens"] = outputTokens
	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": usageDelta,
	})
	send("message_stop", map[string]any{"type": "message_stop"})

	rl.done(outLen, usage, nil)
}

// handleAnthropicCountTokens returns a rough input token estimate.
//
// Anthropic clients (e.g. Claude Code) call it before sending messages for budget control;
// the upstream lacks this capability, so a character-count approximation suffices; it only needs to be monotonic and sane.
func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST only")
		return
	}
	req, ok := httpx.DecodeJSONRequest[gateway.AnthropicRequest](w, r, func(code int, msg string) {
		writeAnthropicErr(w, code, "invalid_request_error", msg)
	})
	if !ok {
		return
	}
	payload, err := gateway.AnthropicToChatPayload(&req, s.resolveModel(req.Model).ID)
	if err != nil {
		writeAnthropicErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	rawPayload, _ := json.Marshal(payload)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"input_tokens": estTokens(len(rawPayload)),
	})
}

// --- Helpers ---

// estTokens roughly estimates tokens from character count (1 token ~= 2 characters).
func estTokens(chars int) int {
	if chars <= 0 {
		return 0
	}
	return chars/2 + 1
}

// writeAnthropicErr writes an error in Anthropic's error structure.
func writeAnthropicErr(w http.ResponseWriter, code int, typ, msg string) {
	httpx.WriteJSON(w, code, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

// requestTimeout returns the request timeout from settings.
// requestTimeout returns the overall per-request budget.
//
// Defaults and range validation are defined centrally in store.Settings.Normalize / Validate;
// this no longer repeats "<=0 means 600" — that fallback used to be scattered across three places.
func (s *Server) requestTimeout() time.Duration {
	return s.Store.Settings().RuntimeView().RequestTimeout
}
