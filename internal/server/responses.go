package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"autodeepai/internal/platform/httpx"
	"autodeepai/internal/platform/jsonx"
	"autodeepai/internal/platform/logx"
	"autodeepai/internal/protocol/gateway"
	"autodeepai/internal/protocol/respstate"
	"autodeepai/internal/upstream/deepai"
)

// handleResponses is the entry point of /v1/responses.
//
// Two paths:
//   - models with api=openai-responses in the catalog: pass through unchanged to the upstream /responses;
//   - other models: translate the Responses request into Chat Completions and then synthesize the result
//     into a Responses object / event stream.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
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

	model, modelOK := s.resolveModelOK(requestModelName(payload))
	if !modelOK {
		httpx.WriteErr(w, http.StatusNotFound, s.unknownModelMessage(requestModelName(payload)), "invalid_request_error")
		return
	}
	payload["model"] = model.ID
	stream, _ := payload["stream"].(bool)
	affinity := sessionAffinity(r, payload)
	key := extractKey(r)
	promptLen := estimatePromptLen(payload)

	rls := s.newReqLog(key, nil, model.ID, "responses", stream, start, promptLen).withHistory(payload).withClient(r).withAffinity(affinity)
	// Record "this turn's new input" and the continuation parent id first: replay replaces payload["input"] with the full
	// history, after which the delta is unavailable (the store keeps only deltas + checkpoints; the full history is reassembled from the chain).
	turn := &respstate.Turn{
		Input:        respstate.InputItems(payload),
		Instructions: jsonx.StrOf(payload["instructions"]),
		Parent:       jsonx.StrOf(payload["previous_response_id"]),
	}
	if p := gateway.StatefulParam(payload); p != "" {
		//
		// previous_response_id: the synthesis path now replays context via the server-side history store instead of returning 400 directly (the root cause of "amnesia"). Only a failed replay falls back to an explicit 400.
		//
		// conversation / item_reference need server-side sessions/items saved by the upstream, which the gateway cannot rebuild, so they keep the explicit 400 and are documented clearly.
		if !model.IsResponses() && p == "previous_response_id" {
			prevID := jsonx.StrOf(payload["previous_response_id"])
			outcome, msg := s.history.Replay(payload, prevID, model.ID, model.ContextWindow)
			switch outcome {
			case respstate.NotFound:
				s.metrics.AddStateful(p, true)
				httpx.WriteErr(w, http.StatusBadRequest,
					(&gateway.StatefulParamError{Param: p}).Error(), "unsupported_parameter")
				return
			case respstate.TooLong:
				s.metrics.AddStateful(p, true)
				httpx.WriteErr(w, http.StatusBadRequest, msg, "invalid_request_error")
				return
			}
			s.metrics.AddStateful(p, false) // replayed, counted as a successful continuation
			logx.Info("Responses history replay succeeded", "model", model.ID, "prev", prevID)
		} else if !model.IsResponses() {
			s.metrics.AddStateful(p, true)
			httpx.WriteErr(w, http.StatusBadRequest,
				(&gateway.StatefulParamError{Param: p}).Error(), "unsupported_parameter")
			return
		} else {
			s.metrics.AddStateful(p, false)
			logx.Warn("upstream /responses passthrough with stateful param: continuation capability depends on the upstream",
				"param", p, "model", model.ID)
		}
	}
	if model.IsResponses() {
		s.passthroughResponses(w, r, payload, affinity, rls, turn)
		return
	}

	chatPayload, err := gateway.ResponsesToChatPayload(payload, model.ID)
	if err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if stream {
		s.streamResponsesAsChat(w, r, chatPayload, affinity, rls, turn)
		return
	}
	s.blockingResponsesAsChat(w, r, chatPayload, affinity, rls, turn)
}

// passthroughResponses passes through to the upstream /responses.
func (s *Server) passthroughResponses(w http.ResponseWriter, r *http.Request, payload map[string]any, affinity string, rl reqLog, turn *respstate.Turn) {
	ctx, cancel := httpx.ContextWithTimeout(r, s.requestTimeout())
	defer cancel()

	// Same as above: the upstream defaults to SSE when stream is missing, so it must be sent explicitly.
	payload["stream"] = rl.stream
	body, err := json.Marshal(payload)
	if err != nil {
		rl.doneStatus(http.StatusBadRequest, 0, gateway.Usage{}, err)
		httpx.WriteErr(w, http.StatusBadRequest, "request serialization failed", "invalid_request_error")
		return
	}
	body, fit := compactBeforeSend(body, deepai.PathResponses)
	rl = rl.withOutboundBytes(len(body))
	if fit.Changed {
		rl = rl.withCompacted()
	}
	resp, acct, err := s.openModel(ctx, deepai.PathResponses, body, affinity, s.requestGroup(r), rl.apiKey(), rl.stream, s.requireQuotaFor(rl.model))
	rl.acct = acct
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	defer resp.Body.Close()

	if !rl.stream {
		rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		if err != nil {
			rl.done(0, gateway.Usage{}, err)
			httpx.WriteErr(w, http.StatusBadGateway, "failed to read upstream response: "+err.Error(), "upstream_error")
			return
		}
		var out map[string]any
		if err := json.Unmarshal(rawResp, &out); err != nil {
			// The upstream response is not JSON (HTML login page / SSE frames / plain-text rate-limit notices).
			// Keep passing it through as-is with 200 (the client gets exactly what the upstream sent), but **logging is mandatory**:
			// the old implementation returned right here, so the request vanished entirely from console logs and stats.
			httpx.WriteRawJSON(w, http.StatusOK, rawResp)
			rl.doneStatus(http.StatusOK, 0, gateway.Usage{},
				fmt.Errorf("upstream response is not valid JSON (passed through as-is): %w", err))
			return
		}
		rewriteResponsesModel(out, rl.model)
		usage := gateway.ParseUsage(out["usage"])
		outLen := responsesTextLen(out)
		if jsonx.StrOf(out["status"]) == "completed" {
			s.rememberResponse(turn, out)
		}
		encoded, _ := json.Marshal(out)
		rl.done(outLen, usage, nil)
		httpx.WriteRawJSON(w, http.StatusOK, encoded)
		return
	}

	sw := newSSEWriter(w)
	var (
		usage        gateway.Usage
		outLen       int
		finalResp    map[string]any
		pendingEvent string
	)
	flushPendingEvent := func() {
		if pendingEvent != "" {
			_, _ = w.Write([]byte("event: " + pendingEvent + "\n"))
			pendingEvent = ""
		}
	}
	streamErr := forEachSSEFrame(resp.Body, func(f sseFrame) bool {
		if f.Comment != "" {
			_, _ = w.Write([]byte(":" + f.Comment + "\n\n"))
			sw.flush()
			return true
		}
		if f.Event != "" {
			pendingEvent = f.Event
			return true
		}
		if f.Data == "" {
			return true
		}
		if f.Data == sseDone {
			pendingEvent = ""
			sw.done()
			return false
		}
		obj := f.Object
		if obj == nil {
			flushPendingEvent()
			_, _ = w.Write([]byte("data: " + f.Data + "\n\n"))
			sw.flush()
			return true
		}
		rewriteResponsesModel(obj, rl.model)
		// Remember the final response object (with id / output): the basis for streaming replays.
		if jsonx.StrOf(obj["type"]) == "response.completed" {
			if respObj, ok := obj["response"].(map[string]any); ok {
				finalResp = respObj
			}
		}
		if respObj, ok := obj["response"].(map[string]any); ok {
			if u := gateway.ParseUsage(respObj["usage"]); u.TotalTokens > 0 || u.Cost > 0 {
				usage = u
			}
		}
		outLen += responsesEventTextLen(obj)
		// The rewritten object must be written out: writing the original data would drop the model rewrite.
		flushPendingEvent()
		if raw := jsonEvent(obj); raw != nil {
			sw.data(raw)
			return true
		}
		_, _ = w.Write([]byte("data: " + f.Data + "\n\n"))
		sw.flush()
		return true
	})
	if streamErr != nil {
		payload := jsonEvent(map[string]any{
			"type": "error", "message": streamErr.Error(),
		})
		if payload != nil {
			sw.event("error", payload)
		}
	}
	if streamErr == nil {
		s.rememberResponse(turn, finalResp)
	}
	rl.done(outLen, usage, streamErr)
}

// blockingResponsesAsChat synthesizes a Responses response via Chat Completions.
func (s *Server) blockingResponsesAsChat(w http.ResponseWriter, r *http.Request, chatPayload map[string]any, affinity string, rl reqLog, turn *respstate.Turn) {
	ctx, cancel := httpx.ContextWithTimeout(r, s.requestTimeout())
	defer cancel()

	out, acct, outBytes, compacted, err := s.callJSON(ctx, deepai.PathChat, chatPayload, affinity, s.requestGroup(r), rl.apiKey(), s.requireQuotaFor(rl.model))
	if outBytes > 0 {
		rl = rl.withOutboundBytes(outBytes)
	}
	if compacted {
		rl = rl.withCompacted()
	}
	rl.acct = acct
	if err != nil {
		rl.done(0, gateway.Usage{}, err)
		writeUpstreamErr(w, err)
		return
	}
	respObj := gateway.ChatToResponsesObject(out, rl.model)
	usage := gateway.ParseUsage(out["usage"])
	outLen := responsesTextLen(respObj)

	s.rememberResponse(turn, respObj)
	rl.done(outLen, usage, nil)
	httpx.WriteJSON(w, http.StatusOK, respObj)
}

// streamResponsesAsChat synthesizes a Responses event stream from the Chat Completions stream.
func (s *Server) streamResponsesAsChat(w http.ResponseWriter, r *http.Request, chatPayload map[string]any, affinity string, rl reqLog, turn *respstate.Turn) {
	ctx, cancel := httpx.ContextWithTimeout(r, s.requestTimeout())
	defer cancel()

	body, err := json.Marshal(chatPayload)
	if err != nil {
		rl.doneStatus(http.StatusBadRequest, 0, gateway.Usage{}, err)
		httpx.WriteErr(w, http.StatusBadRequest, "request serialization failed", "invalid_request_error")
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
		writeUpstreamErr(w, err)
		return
	}
	defer resp.Body.Close()

	sw := newSSEWriter(w)
	gen := newResponsesStreamGen(sw, rl.model)
	gen.created()

	var (
		usage  gateway.Usage
		outLen int
	)
	streamErr := forEachChatChunk(resp.Body, func(chunk map[string]any) bool {
		if u := gateway.ParseUsage(chunk["usage"]); u.TotalTokens > 0 || u.Cost > 0 {
			usage = u
		}
		d, finish := chatChunkDelta(chunk)
		if d.Reasoning != "" {
			gen.reasoning(d.Reasoning)
			outLen += len([]rune(d.Reasoning))
		}
		if d.Content != "" {
			gen.textDelta(d.Content)
			outLen += len([]rune(d.Content))
		}
		for _, tc := range d.ToolCalls {
			gen.toolCall(tc.Index, tc.ID, tc.Name, tc.Args)
		}
		if finish != "" {
			gen.finishReason = finish
		}
		return true
	})

	if streamErr != nil {
		gen.fail(streamErr)
	} else {
		gen.complete(usage)
		s.rememberResponse(turn, gen.finalResponse)
	}
	rl.done(outLen, usage, streamErr)
}

// --- Helpers ---

// rememberResponse extracts id / output from the final Responses object and writes them into the history store.
// Only responses that completed successfully (with id and output) are remembered.
func (s *Server) rememberResponse(turn *respstate.Turn, resp map[string]any) {
	if resp == nil || s.history == nil || jsonx.StrOf(resp["status"]) != "completed" {
		return
	}
	id := jsonx.StrOf(resp["id"])
	output, _ := resp["output"].([]any)
	if id == "" || len(output) == 0 {
		return
	}
	s.history.Remember(turn, id, output)
}

// rewriteResponsesModel rewrites model in Responses objects / events to the public model name.
func rewriteResponsesModel(obj map[string]any, publicModel string) {
	if publicModel == "" {
		return
	}
	if _, ok := obj["model"]; ok {
		obj["model"] = publicModel
	}
	if resp, ok := obj["response"].(map[string]any); ok {
		rewriteResponsesModel(resp, publicModel)
	}
}

// responsesTextLen counts the output text length in a Responses object.
func responsesTextLen(obj map[string]any) int {
	msgText := 0
	reasoningText := 0
	output, _ := obj["output"].([]any)
	for _, itemv := range output {
		item, ok := itemv.(map[string]any)
		if !ok {
			continue
		}
		switch jsonx.StrOf(item["type"]) {
		case "message":
			content, _ := item["content"].([]any)
			for _, cv := range content {
				c, ok := cv.(map[string]any)
				if ok {
					msgText += jsonx.LenOfString(c["text"])
				}
			}
		case "reasoning":
			summary, _ := item["summary"].([]any)
			for _, sv := range summary {
				sm, ok := sv.(map[string]any)
				if ok {
					reasoningText += jsonx.LenOfString(sm["text"])
				}
			}
		}
	}
	// output_text is a convenience copy of the message output text; only use it as a fallback
	// when no message text was counted from output[] to avoid double-counting.
	if msgText == 0 {
		if s, ok := obj["output_text"].(string); ok {
			msgText = len([]rune(s))
		}
	}
	return msgText + reasoningText
}

// responsesEventTextLen counts the text delta length of a single stream event.
func responsesEventTextLen(obj map[string]any) int {
	if jsonx.StrOf(obj["type"]) == "response.output_text.delta" {
		return len([]rune(jsonx.StrOf(obj["delta"])))
	}
	if jsonx.StrOf(obj["type"]) == "response.reasoning_summary_text.delta" {
		return len([]rune(jsonx.StrOf(obj["delta"])))
	}
	return 0
}
