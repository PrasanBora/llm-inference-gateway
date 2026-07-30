package mockprovider

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// This file emulates Gemini's generateContent API, which disagrees with both
// other wire formats on nearly every axis:
//
//   - the conversation is `contents`, each turn a list of `parts`;
//   - roles are "user" and "model" — there is NO system role;
//   - the system prompt is a separate `systemInstruction` object;
//   - tools are one object holding a `functionDeclarations` array;
//   - a tool result is a `functionResponse` part keyed by function NAME, because
//     there is no call id anywhere in the protocol;
//   - a tool call is a `functionCall` part with `args` as a parsed OBJECT, and it
//     arrives WHOLE rather than as streamed argument fragments;
//   - `finishReason` is "STOP" even when the model emitted a function call, so
//     canonical tool_calls has to be derived from the parts, not the enum;
//   - the model and the action share one path segment, and streaming is a
//     different action plus an `alt=sse` query parameter;
//   - a stream has no sentinel and no terminal event: it just ends;
//   - a pre-generation safety block returns HTTP 200 with no candidates.
//
// That last one is the failure that does not look like a failure (06 §7.2).

type generateContentRequest struct {
	Contents []struct {
		Role  string `json:"role"`
		Parts []struct {
			Text             string          `json:"text"`
			InlineData       json.RawMessage `json:"inlineData"`
			FunctionCall     json.RawMessage `json:"functionCall"`
			FunctionResponse json.RawMessage `json:"functionResponse"`
		} `json:"parts"`
	} `json:"contents"`

	SystemInstruction json.RawMessage `json:"systemInstruction"`

	Tools []struct {
		FunctionDeclarations []struct {
			Name string `json:"name"`
		} `json:"functionDeclarations"`
	} `json:"tools"`

	GenerationConfig *struct {
		MaxOutputTokens *int     `json:"maxOutputTokens"`
		Temperature     *float64 `json:"temperature"`
		TopP            *float64 `json:"topP"`
	} `json:"generationConfig"`
}

func (s *Server) handleGenerateContent(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)

	model, action, ok := strings.Cut(r.PathValue("spec"), ":")
	if !ok || model == "" {
		writeGeminiError(w, http.StatusBadRequest, "path must be models/{model}:{action}")
		return
	}

	streaming := action == "streamGenerateContent"
	if !streaming && action != "generateContent" {
		writeGeminiError(w, http.StatusNotFound, "unknown action "+action)
		return
	}
	// Without alt=sse this endpoint returns a JSON array rather than an event
	// stream, which no SSE reader can consume. Rejecting the omission here means
	// an adapter cannot ship having forgotten it.
	if streaming && r.URL.Query().Get("alt") != "sse" {
		writeGeminiError(w, http.StatusBadRequest,
			"streamGenerateContent requires alt=sse for event-stream delivery")
		return
	}

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "unreadable request body")
		return
	}
	s.reportRequest(raw)

	var req generateContentRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "malformed request body")
		return
	}
	if len(req.Contents) == 0 {
		writeGeminiError(w, http.StatusBadRequest, "contents must not be empty")
		return
	}
	for _, c := range req.Contents {
		// There is genuinely no system role in this protocol. An adapter that
		// left the canonical system turn in the conversation would 400 here
		// instead of silently sending an unconditioned prompt.
		if c.Role != "user" && c.Role != "model" {
			writeGeminiError(w, http.StatusBadRequest, "invalid content role "+c.Role)
			return
		}
	}

	behavior := s.behavior(r)
	if s.preResponse(w, r, behavior, writeGeminiError) {
		return
	}

	if behavior == BehaviorPromptBlocked {
		// HTTP 200, no candidates, a block reason instead of an answer.
		writeJSON(w, http.StatusOK, map[string]any{
			"promptFeedback": map[string]any{
				"blockReason":   "SAFETY",
				"safetyRatings": []map[string]any{{"category": "HARM_CATEGORY_HARASSMENT", "probability": "HIGH"}},
			},
			"usageMetadata": geminiUsage(s.InputTokens, 0),
			"modelVersion":  model,
		})
		return
	}

	if streaming {
		s.streamGenerateContent(w, r, model, req, behavior)
		return
	}
	s.unaryGenerateContent(w, model, req, behavior)
}

func (s *Server) unaryGenerateContent(w http.ResponseWriter, model string, req generateContentRequest, behavior Behavior) {
	parts := []map[string]any{{"text": s.Text}}
	finish := "STOP"
	out := s.OutputTokens

	switch behavior {
	case BehaviorToolCall:
		// Note the finishReason: still STOP. The tool call is discoverable only
		// from the parts.
		parts = []map[string]any{{
			"functionCall": map[string]any{
				"name": geminiToolName(req),
				"args": map[string]any{"location": "Paris"},
			},
		}}
	case BehaviorMaxTokens:
		finish = "MAX_TOKENS"
	case BehaviorRefusal:
		finish = "SAFETY"
	case BehaviorUnknownStop:
		finish = strings.ToUpper(UnknownStopReason)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"candidates": []map[string]any{{
			"index":        0,
			"content":      map[string]any{"role": "model", "parts": parts},
			"finishReason": finish,
			"safetyRatings": []map[string]any{
				{"category": "HARM_CATEGORY_HARASSMENT", "probability": "NEGLIGIBLE"},
			},
		}},
		"usageMetadata": geminiUsage(s.InputTokens, out),
		"modelVersion":  model,
		"responseId":    "resp_mock_1",
	})
}

func (s *Server) streamGenerateContent(
	w http.ResponseWriter,
	r *http.Request,
	model string,
	req generateContentRequest,
	behavior Behavior,
) {
	send, ok := sseSender(w)
	if !ok {
		writeGeminiError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	// Every chunk is a whole GenerateContentResponse carrying CUMULATIVE usage,
	// so prompt tokens are known from the first chunk onward — the opposite of a
	// provider that withholds usage until the end.
	chunkOf := func(parts []map[string]any, finish string, out int) map[string]any {
		candidate := map[string]any{
			"index":   0,
			"content": map[string]any{"role": "model", "parts": parts},
		}
		if finish != "" {
			candidate["finishReason"] = finish
		}
		return map[string]any{
			"candidates":    []map[string]any{candidate},
			"usageMetadata": geminiUsage(s.InputTokens, out),
			"modelVersion":  model,
			"responseId":    "resp_mock_stream_1",
		}
	}

	if behavior == BehaviorToolCall {
		if !s.pace(r) {
			return
		}
		// A function call is delivered in one piece; there is no fragmentation
		// to stream. An adapter still has to emit it as canonical tool-call
		// fragments that concatenate to valid JSON (05 §7.2) — here, one
		// fragment that is already the whole payload.
		send("", chunkOf([]map[string]any{{
			"functionCall": map[string]any{
				"name": geminiToolName(req),
				"args": map[string]any{"location": "Paris"},
			},
		}}, "STOP", s.OutputTokens))
		return
	}

	finish := "STOP"
	switch behavior {
	case BehaviorMaxTokens:
		finish = "MAX_TOKENS"
	case BehaviorRefusal:
		finish = "SAFETY"
	case BehaviorUnknownStop:
		finish = strings.ToUpper(UnknownStopReason)
	}

	words := strings.Fields(s.Text)
	for i, word := range words {
		if !s.pace(r) {
			return
		}
		text := word
		if i < len(words)-1 {
			text += " "
		}

		// The final chunk carries the finishReason; earlier ones carry none.
		last := i == len(words)-1
		stop := ""
		out := 0
		if last {
			stop, out = finish, s.OutputTokens
		}

		if !send("", chunkOf([]map[string]any{{"text": text}}, stop, out)) {
			s.cancellations.Add(1)
			return
		}

		if behavior == BehaviorTruncate && i == 0 {
			// The connection simply ends. There is no sentinel to withhold, so
			// "did this stream finish?" is answerable only from whether a
			// finishReason was ever seen.
			return
		}
		if behavior == BehaviorStall && i == 0 {
			<-r.Context().Done()
			s.cancellations.Add(1)
			return
		}
	}
}

func geminiToolName(req generateContentRequest) string {
	for _, t := range req.Tools {
		if len(t.FunctionDeclarations) > 0 {
			return t.FunctionDeclarations[0].Name
		}
	}
	return ToolName
}

func geminiUsage(in, out int) map[string]any {
	return map[string]any{
		"promptTokenCount":        in,
		"candidatesTokenCount":    out,
		"cachedContentTokenCount": 0,
		// Thought tokens are billed but never delivered to the caller, and they
		// are NOT included in candidatesTokenCount — so an adapter that ignores
		// this field under-reports what the request actually cost.
		"thoughtsTokenCount": 0,
		"totalTokenCount":    in + out,
	}
}

func writeGeminiError(w http.ResponseWriter, status int, message string) {
	status2name := map[int]string{
		http.StatusBadRequest:          "INVALID_ARGUMENT",
		http.StatusUnauthorized:        "UNAUTHENTICATED",
		http.StatusForbidden:           "PERMISSION_DENIED",
		http.StatusNotFound:            "NOT_FOUND",
		http.StatusTooManyRequests:     "RESOURCE_EXHAUSTED",
		http.StatusInternalServerError: "INTERNAL",
		529:                            "UNAVAILABLE",
	}
	name, ok := status2name[status]
	if !ok {
		name = "UNKNOWN"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": message,
			"status":  name,
		},
	})
}
