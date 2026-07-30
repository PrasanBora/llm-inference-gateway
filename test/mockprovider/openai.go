package mockprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// This file emulates the OpenAI Chat Completions API. Every way it differs from
// the Anthropic emulation above is a difference the adapter has to absorb:
//
//   - the system prompt is a message with role "system", not a top-level field;
//   - temperature and top_p are ACCEPTED, not rejected;
//   - tool calls ride in a `tool_calls` array with arguments as a JSON STRING;
//   - stream frames are unnamed `chat.completion.chunk` objects;
//   - the stream ends with a literal `[DONE]` sentinel;
//   - usage is withheld unless the request opts in via stream_options.
//
// The last one is the sharpest: an adapter that forgets the opt-in gets a
// perfectly valid stream with no token counts, and the cost record for every
// streamed request is silently wrong.

type chatCompletionsRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"messages"`

	MaxCompletionTokens *int     `json:"max_completion_tokens"`
	MaxTokens           *int     `json:"max_tokens"`
	Temperature         *float64 `json:"temperature"`
	TopP                *float64 `json:"top_p"`
	Stream              bool     `json:"stream"`
	StreamOptions       *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "unreadable request body")
		return
	}
	s.reportRequest(raw)

	var req chatCompletionsRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "malformed request body")
		return
	}
	if len(req.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "messages must not be empty")
		return
	}
	// The legacy parameter was retired on current models and is now rejected,
	// not ignored — so an adapter that emits it fails here rather than silently
	// generating an unbounded response in production.
	if req.MaxTokens != nil {
		writeOpenAIError(w, http.StatusBadRequest,
			"'max_tokens' is not supported on this model; use 'max_completion_tokens'")
		return
	}

	behavior := s.behavior(r)
	if s.preResponse(w, r, behavior, writeOpenAIError) {
		return
	}

	if req.Stream {
		s.streamChatCompletion(w, r, req, behavior)
		return
	}
	s.unaryChatCompletion(w, req, behavior)
}

func (s *Server) unaryChatCompletion(w http.ResponseWriter, req chatCompletionsRequest, behavior Behavior) {
	message := map[string]any{"role": "assistant", "content": s.Text}
	finish := "stop"

	switch behavior {
	case BehaviorToolCall:
		finish = "tool_calls"
		message = map[string]any{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []map[string]any{{
				"id":   "call_mock_1",
				"type": "function",
				"function": map[string]any{
					"name":      openAIToolName(req),
					"arguments": argumentsJSON,
				},
			}},
		}
	case BehaviorMaxTokens:
		finish = "length"
	case BehaviorRefusal:
		// Safety intervention surfaces in a dedicated `refusal` field with the
		// content nulled — a different shape from a stop-reason enum, and the
		// adapter must still normalize it to canonical content_filter.
		finish = "content_filter"
		message = map[string]any{"role": "assistant", "content": nil, "refusal": "I can't help with that."}
	case BehaviorUnknownStop:
		finish = UnknownStopReason
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl_mock_1",
		"object":  "chat.completion",
		"created": 1751731200,
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": openAIUsage(s.InputTokens, s.OutputTokens),
	})
}

func (s *Server) streamChatCompletion(w http.ResponseWriter, r *http.Request, req chatCompletionsRequest, behavior Behavior) {
	send, ok := sseSender(w)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	chunk := func(choices []map[string]any, usage map[string]any) map[string]any {
		out := map[string]any{
			"id":      "chatcmpl_mock_stream_1",
			"object":  "chat.completion.chunk",
			"created": 1751731200,
			"model":   req.Model,
			"choices": choices,
		}
		if usage != nil {
			out["usage"] = usage
		}
		return out
	}

	// The role-only opening chunk carries no content and no usage. There is no
	// prompt-token count available until the very end, which is why a cancelled
	// stream on this provider cannot be settled against provider-reported input
	// tokens the way it can on a provider that reports them up front.
	send("", chunk([]map[string]any{{
		"index": 0,
		"delta": map[string]any{"role": "assistant", "content": ""},
	}}, nil))

	finish := "stop"
	switch behavior {
	case BehaviorMaxTokens:
		finish = "length"
	case BehaviorRefusal:
		finish = "content_filter"
	case BehaviorUnknownStop:
		finish = UnknownStopReason
	}

	switch behavior {
	case BehaviorToolCall:
		finish = "tool_calls"
		if !s.streamOpenAIToolCall(r, send, chunk, req) {
			return
		}

	case BehaviorRefusal:
		// The refusal text streams in its own delta field, not as content.
		if !s.pace(r) {
			return
		}
		send("", chunk([]map[string]any{{
			"index": 0,
			"delta": map[string]any{"refusal": "I can't help with that."},
		}}, nil))

	default:
		words := strings.Fields(s.Text)
		for i, word := range words {
			if !s.pace(r) {
				return
			}
			text := word
			if i < len(words)-1 {
				text += " "
			}
			if !send("", chunk([]map[string]any{{
				"index": 0,
				"delta": map[string]any{"content": text},
			}}, nil)) {
				s.cancellations.Add(1)
				return
			}

			if behavior == BehaviorTruncate && i == 0 {
				// No finish_reason chunk and no [DONE]: the adapter must call
				// this a terminal error rather than a clean done (10 §2.5).
				return
			}
			if behavior == BehaviorStall && i == 0 {
				<-r.Context().Done()
				s.cancellations.Add(1)
				return
			}
		}
	}

	send("", chunk([]map[string]any{{
		"index":         0,
		"delta":         map[string]any{},
		"finish_reason": finish,
	}}, nil))

	// Usage rides on a final choices-empty chunk, and only when the request
	// opted in. Withholding it otherwise is the real behavior, and it is what
	// makes the opt-in an adapter obligation rather than a nicety (06 §5.6).
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		send("", chunk([]map[string]any{}, openAIUsage(s.InputTokens, s.OutputTokens)))
	}
	sseRaw(w, "[DONE]")
}

func (s *Server) streamOpenAIToolCall(
	r *http.Request,
	send sender,
	chunk func([]map[string]any, map[string]any) map[string]any,
	req chatCompletionsRequest,
) bool {
	// The id, type, and name arrive once, on the first fragment for this call.
	if !s.pace(r) {
		return false
	}
	if !send("", chunk([]map[string]any{{
		"index": 0,
		"delta": map[string]any{"tool_calls": []map[string]any{{
			"index": 0,
			"id":    "call_mock_1",
			"type":  "function",
			"function": map[string]any{
				"name":      openAIToolName(req),
				"arguments": "",
			},
		}}},
	}}, nil)) {
		s.cancellations.Add(1)
		return false
	}

	for _, frag := range argumentFragments {
		if !s.pace(r) {
			return false
		}
		if !send("", chunk([]map[string]any{{
			"index": 0,
			"delta": map[string]any{"tool_calls": []map[string]any{{
				"index":    0,
				"function": map[string]any{"arguments": frag},
			}}},
		}}, nil)) {
			s.cancellations.Add(1)
			return false
		}
	}
	return true
}

func openAIToolName(req chatCompletionsRequest) string {
	if len(req.Tools) > 0 {
		return req.Tools[0].Function.Name
	}
	return ToolName
}

func openAIUsage(in, out int) map[string]any {
	return map[string]any{
		"prompt_tokens":         in,
		"completion_tokens":     out,
		"total_tokens":          in + out,
		"prompt_tokens_details": map[string]any{"cached_tokens": 0},
		// Reasoning tokens are billed as output and are already counted inside
		// completion_tokens; they are broken out here only so an adapter can see
		// how much of the bill the caller never gets to read.
		"completion_tokens_details": map[string]any{"reasoning_tokens": 0},
	}
}

func writeOpenAIError(w http.ResponseWriter, status int, message string) {
	errType := "server_error"
	code := "internal_error"
	switch status {
	case http.StatusTooManyRequests:
		errType, code = "rate_limit_error", "rate_limit_exceeded"
	case http.StatusBadRequest:
		errType, code = "invalid_request_error", "invalid_value"
	case http.StatusUnauthorized:
		errType, code = "invalid_request_error", "invalid_api_key"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
			"param":   nil,
		},
	})
}
