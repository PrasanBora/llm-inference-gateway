package canonical

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// The wire form of `model` must stay a bare string in the common case. A caller
// writing {"model": "chat-default"} is the documented contract (05 §5.5), and a
// change to an object form would be a breaking change.
func TestTargetRoundTripsAsBareStringAndAsSelector(t *testing.T) {
	t.Run("logical id", func(t *testing.T) {
		var got Target
		if err := json.Unmarshal([]byte(`"chat-default"`), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.Logical != "chat-default" || got.Select != nil {
			t.Fatalf("got %+v, want the logical id", got)
		}
		out, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if string(out) != `"chat-default"` {
			t.Errorf("marshalled to %s, want a bare string", out)
		}
	})

	t.Run("capability selector", func(t *testing.T) {
		var got Target
		body := `{"select":{"requires":["tools"],"optimize":"cost","min_context":128000}}`
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.Select == nil {
			t.Fatal("selector was not parsed")
		}
		if got.Select.MinContext != 128000 || got.Select.Optimize != "cost" {
			t.Errorf("selector = %+v", got.Select)
		}
		if len(got.Select.Requires) != 1 || got.Select.Requires[0] != CapTools {
			t.Errorf("requires = %v", got.Select.Requires)
		}
	})

	t.Run("rejects a shapeless object", func(t *testing.T) {
		var got Target
		if err := json.Unmarshal([]byte(`{"nope":1}`), &got); err == nil {
			t.Error("expected an error for an object with no select field")
		}
	})
}

// Content must accept both a plain string and a typed-part array, and must
// re-serialize in the form it was given — a caller that sent a string should
// not get an array back (05 §5.2, §5.4).
func TestContentRoundTrip(t *testing.T) {
	t.Run("text stays a string", func(t *testing.T) {
		var c Content
		if err := json.Unmarshal([]byte(`"hello"`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !c.IsText() || c.Text != "hello" {
			t.Fatalf("got %+v", c)
		}
		out, _ := json.Marshal(c)
		if string(out) != `"hello"` {
			t.Errorf("marshalled to %s, want a bare string", out)
		}
	})

	t.Run("multimodal parts", func(t *testing.T) {
		body := `[{"type":"text","text":"what is this?"},
		          {"type":"image","source":{"kind":"url","url":"https://example.com/x.png"}}]`
		var c Content
		if err := json.Unmarshal([]byte(body), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(c.Parts) != 2 {
			t.Fatalf("parts = %d, want 2", len(c.Parts))
		}
		if c.Parts[1].Source.Kind != SourceURL {
			t.Errorf("source kind = %q", c.Parts[1].Source.Kind)
		}
		// String() concatenates only text, for estimation and logging.
		if c.String() != "what is this?" {
			t.Errorf("String() = %q", c.String())
		}
	})
}

func TestToolChoiceRoundTrip(t *testing.T) {
	for _, mode := range []string{"auto", "none", "required"} {
		var tc ToolChoice
		if err := json.Unmarshal([]byte(`"`+mode+`"`), &tc); err != nil {
			t.Fatalf("unmarshal %q: %v", mode, err)
		}
		if tc.Mode != mode {
			t.Errorf("mode = %q, want %q", tc.Mode, mode)
		}
		out, _ := json.Marshal(tc)
		if string(out) != `"`+mode+`"` {
			t.Errorf("marshalled to %s", out)
		}
	}

	var pinned ToolChoice
	body := `{"type":"function","function":{"name":"get_weather"}}`
	if err := json.Unmarshal([]byte(body), &pinned); err != nil {
		t.Fatalf("unmarshal pinned: %v", err)
	}
	if pinned.Name != "get_weather" {
		t.Errorf("name = %q", pinned.Name)
	}
}

// Every code in the taxonomy must carry the HTTP status and retryability the
// contract publishes (05 §8.2). A drift here silently changes client behavior.
func TestErrorTaxonomyMatchesTheContract(t *testing.T) {
	want := map[Code]struct {
		status    int
		retryable bool
	}{
		CodeUnauthenticated:       {http.StatusUnauthorized, false},
		CodePermissionDenied:      {http.StatusForbidden, false},
		CodeInvalidRequest:        {http.StatusBadRequest, false},
		CodeCapabilityUnsupported: {http.StatusUnprocessableEntity, false},
		CodeRateLimited:           {http.StatusTooManyRequests, true},
		CodeBudgetExceeded:        {http.StatusTooManyRequests, false},
		CodeProviderUnavailable:   {http.StatusServiceUnavailable, true},
		CodeTimeout:               {http.StatusGatewayTimeout, true},
		CodeContentFiltered:       {http.StatusUnprocessableEntity, false},
		CodeInternal:              {http.StatusInternalServerError, false},
	}

	for code, expect := range want {
		err := Newf(code, "test")
		if err.Status != expect.status {
			t.Errorf("%s: status = %d, want %d", code, err.Status, expect.status)
		}
		if err.Retryable != expect.retryable {
			t.Errorf("%s: retryable = %v, want %v", code, err.Retryable, expect.retryable)
		}
	}

	// rate_limited and budget_exceeded share a status but differ in
	// retryability, because the caller's correct action differs: back off and
	// retry, versus stop and raise the budget (05 §8.3 rule 1).
	rl, be := Newf(CodeRateLimited, "x"), Newf(CodeBudgetExceeded, "x")
	if rl.Status != be.Status {
		t.Error("rate_limited and budget_exceeded should share HTTP 429")
	}
	if rl.Retryable == be.Retryable {
		t.Error("rate_limited and budget_exceeded must differ in retryability")
	}
}

// The wrapped cause is available to server-side logs but must never serialize —
// an upstream body can echo a credential or prompt content (14 §6, §7).
func TestWrappedCauseIsNeverSerialized(t *testing.T) {
	secret := "sk-ant-SUPERSECRET"
	cause := fmt.Errorf("upstream said: %s", secret)

	err := Wrap(CodeProviderUnavailable, cause, "the provider is unavailable")

	body, marshalErr := json.Marshal(err.Envelope())
	if marshalErr != nil {
		t.Fatalf("marshal: %v", marshalErr)
	}
	if got := string(body); contains(got, secret) {
		t.Fatalf("the wrapped cause leaked into the serialized error: %s", got)
	}

	// It is still reachable for logging.
	if !errors.Is(err.Unwrap(), cause) {
		t.Error("the cause should be reachable via Unwrap for server-side logs")
	}
	if !contains(err.Error(), secret) {
		t.Error("Error() should include the cause, for logs")
	}
}

func contains(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) &&
		(func() bool {
			for i := 0; i+len(needle) <= len(haystack); i++ {
				if haystack[i:i+len(needle)] == needle {
					return true
				}
			}
			return false
		})()
}

// An arbitrary Go error must never escape as a raw error string; it becomes a
// typed internal error.
func TestAsErrorNormalizesUnknownErrors(t *testing.T) {
	got := AsError(errors.New("some internal detail"))
	if got.Code != CodeInternal {
		t.Errorf("code = %q, want internal", got.Code)
	}
	if contains(got.Message, "some internal detail") {
		t.Error("the raw error string must not become the caller-visible message")
	}

	canonicalErr := Newf(CodeRateLimited, "slow down")
	if AsError(fmt.Errorf("wrapped: %w", canonicalErr)).Code != CodeRateLimited {
		t.Error("AsError should find a canonical error through a wrap chain")
	}
}

// Capability requirements are derived from the request's own shape, which is
// what makes a mismatch explicit rather than silent (06 §3).
func TestRequiredCapabilitiesDerivation(t *testing.T) {
	temp := 0.7
	seed := int64(42)

	tests := []struct {
		name string
		req  Request
		want Capability
	}{
		{"streaming", Request{Stream: true}, CapStreaming},
		{"tools", Request{Tools: []Tool{{Type: "function"}}}, CapTools},
		{"seed", Request{Seed: &seed}, CapSeed},
		{"temperature", Request{Temperature: &temp}, CapSamplingParams},
		{"json schema", Request{ResponseFormat: &ResponseFormat{Type: "json_schema"}}, CapJSONSchema},
		{"json object", Request{ResponseFormat: &ResponseFormat{Type: "json_object"}}, CapJSONMode},
		{"vision", Request{Messages: []Message{{
			Content: Content{Parts: []ContentPart{{Type: PartImage}}},
		}}}, CapVision},
		{"audio", Request{Messages: []Message{{
			Content: Content{Parts: []ContentPart{{Type: PartAudio}}},
		}}}, CapAudioInput},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RequiredCapabilities(&tc.req)
			for _, c := range got {
				if c == tc.want {
					return
				}
			}
			t.Errorf("RequiredCapabilities = %v, want it to include %q", got, tc.want)
		})
	}
}

func TestMissingReportsUndeclaredCapabilities(t *testing.T) {
	mc := ModelCapabilities{
		Provider: "test", Model: "m",
		Capabilities: map[Capability]bool{
			CapStreaming: true,
			CapTools:     false,
		},
	}

	req := &Request{Stream: true, Tools: []Tool{{Type: "function"}}}
	missing := Missing(mc, req)

	if len(missing) != 1 || missing[0] != CapTools {
		t.Errorf("missing = %v, want [tools]", missing)
	}

	if got := Missing(mc, &Request{Stream: true}); len(got) != 0 {
		t.Errorf("missing = %v, want empty for a satisfiable request", got)
	}
}

// /v1/models output must be deterministic: a varying body is a cache
// invalidator and a noisy diff for consumers.
func TestCapabilityListIsDeterministic(t *testing.T) {
	mc := ModelCapabilities{Capabilities: map[Capability]bool{
		CapVision: true, CapStreaming: true, CapTools: true, CapLogprobs: false,
	}}

	first := mc.List()
	for i := 0; i < 20; i++ {
		got := mc.List()
		if len(got) != len(first) {
			t.Fatalf("length varies between calls: %d vs %d", len(got), len(first))
		}
		for j := range got {
			if got[j] != first[j] {
				t.Fatalf("order varies between calls: %v vs %v", got, first)
			}
		}
	}
	if len(first) != 3 {
		t.Errorf("list = %v, want only the three declared-true capabilities", first)
	}
}
