package mockprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// This file emulates the Anthropic Messages API: a top-level `system` field, a
// typed SSE event per state change, tool calls as content blocks, and sampling
// parameters that are REJECTED rather than ignored.

type messagesRequest struct {
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
	Stream    bool   `json:"stream"`
	System    []struct {
		Text string `json:"text"`
	} `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Temperature *float64 `json:"temperature"`
	TopP        *float64 `json:"top_p"`
	Tools       []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "unreadable request body")
		return
	}
	s.reportRequest(raw)

	var req messagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "malformed request body")
		return
	}

	// Faithfully reproduce the real constraint that current Claude models
	// reject sampling parameters rather than ignoring them. Without this the
	// mock would let a translation bug through that production would not.
	if req.Temperature != nil || req.TopP != nil {
		writeAnthropicError(w, http.StatusBadRequest,
			"temperature and top_p are not supported on this model")
		return
	}
	if req.MaxTokens <= 0 {
		writeAnthropicError(w, http.StatusBadRequest,
			"max_tokens is required and must be positive")
		return
	}

	behavior := s.behavior(r)
	if s.preResponse(w, r, behavior, writeAnthropicError) {
		return
	}

	if req.Stream {
		s.streamMessage(w, r, req, behavior)
		return
	}
	s.unaryMessage(w, req, behavior)
}

func (s *Server) unaryMessage(w http.ResponseWriter, req messagesRequest, behavior Behavior) {
	stopReason := "end_turn"
	content := []map[string]any{{"type": "text", "text": s.Text}}

	switch behavior {
	case BehaviorToolCall:
		stopReason = "tool_use"
		content = []map[string]any{{
			"type":  "tool_use",
			"id":    "toolu_mock_1",
			"name":  anthropicToolName(req),
			"input": map[string]any{"location": "Paris"},
		}}
	case BehaviorMaxTokens:
		stopReason = "max_tokens"
	case BehaviorRefusal:
		stopReason = "refusal"
	case BehaviorUnknownStop:
		stopReason = UnknownStopReason
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":            "msg_mock_1",
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         anthropicUsage(s.InputTokens, s.OutputTokens),
	})
}

func (s *Server) streamMessage(w http.ResponseWriter, r *http.Request, req messagesRequest, behavior Behavior) {
	send, ok := sseSender(w)
	if !ok {
		writeAnthropicError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":      "msg_mock_stream_1",
			"type":    "message",
			"role":    "assistant",
			"model":   req.Model,
			"content": []any{},
			"usage":   anthropicUsage(s.InputTokens, 0),
		},
	})

	if behavior == BehaviorToolCall {
		s.streamMessageToolCall(r, send, req)
		return
	}

	send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	})

	words := strings.Fields(s.Text)
	for i, word := range words {
		if !s.pace(r) {
			return
		}

		chunk := word
		if i < len(words)-1 {
			chunk += " "
		}
		if !send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": chunk},
		}) {
			s.cancellations.Add(1)
			return
		}

		if behavior == BehaviorTruncate && i == 0 {
			// Close mid-stream without a terminal event. The gateway must
			// report an error, not a clean done.
			return
		}
		if behavior == BehaviorStall && i == 0 {
			// Emit nothing further and hold the connection open until the
			// client gives up — the inter-token idle timeout's reason to exist.
			<-r.Context().Done()
			s.cancellations.Add(1)
			return
		}
	}

	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})

	stopReason := "end_turn"
	switch behavior {
	case BehaviorMaxTokens:
		stopReason = "max_tokens"
	case BehaviorRefusal:
		stopReason = "refusal"
	case BehaviorUnknownStop:
		stopReason = UnknownStopReason
	}

	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": anthropicUsage(s.InputTokens, s.OutputTokens),
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func (s *Server) streamMessageToolCall(r *http.Request, send sender, req messagesRequest) {
	send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{
			"type": "tool_use", "id": "toolu_mock_1",
			"name": anthropicToolName(req), "input": map[string]any{},
		},
	})

	// Arguments arrive as fragments that must concatenate to valid JSON by the
	// terminal event (05 §7.2). Splitting mid-token here is deliberate: it is
	// the case a naive consumer gets wrong.
	for _, frag := range argumentFragments {
		if !s.pace(r) {
			return
		}
		if !send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": frag},
		}) {
			s.cancellations.Add(1)
			return
		}
	}

	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
		"usage": anthropicUsage(s.InputTokens, s.OutputTokens),
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func anthropicToolName(req messagesRequest) string {
	if len(req.Tools) > 0 {
		return req.Tools[0].Name
	}
	return ToolName
}

func anthropicUsage(in, out int) map[string]any {
	return map[string]any{
		"input_tokens":                in,
		"output_tokens":               out,
		"cache_read_input_tokens":     0,
		"cache_creation_input_tokens": 0,
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, message string) {
	errType := "api_error"
	switch status {
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	case http.StatusBadRequest:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case 529:
		errType = "overloaded_error"
	}
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": message},
	})
}
