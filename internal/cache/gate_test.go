package cache

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// simpleRequest is a minimal, deterministic, tool-free request: the shape the gate
// should admit by default.
func simpleRequest() *canonical.Request {
	return &canonical.Request{
		Model:       canonical.Target{Logical: "chat-default"},
		Messages:    []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		Temperature: ptrFloat(0),
	}
}

// TestGateDirectiveModes covers all four per-request modes plus the unset default
// (05 §5.1, 07 §6.3). The read/write split is the whole point: two of the four
// modes deliberately do one and not the other.
func TestGateDirectiveModes(t *testing.T) {
	policy := DefaultPolicy()

	tests := []struct {
		name      string
		mode      Mode
		wantRead  bool
		wantWrite bool
	}{
		// Absent directive: platform policy decides, and the exact tier is
		// on-by-default where the request is safe (07 §12.1).
		{"default", ModeDefault, true, true},
		// allow reads and writes, and additionally unlocks non-determinism (see
		// TestGateNonDeterminism).
		{"allow", ModeAllow, true, true},
		// deny forces a fresh generation and stores nothing (05 §5.1).
		{"deny", ModeDeny, false, false},
		// readonly serves an existing entry but never persists this one.
		{"readonly", ModeReadOnly, true, false},
		// refresh bypasses the read and writes the fresh result — 07 §6.3's
		// `bypass`.
		{"refresh", ModeRefresh, false, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := simpleRequest()
			if tc.mode != ModeDefault {
				req.Cache = &canonical.CacheControl{Mode: string(tc.mode)}
			}
			d := policy.Gate(GateInput{Request: req})
			if d.Read != tc.wantRead || d.Write != tc.wantWrite {
				t.Fatalf("mode %q: read=%v write=%v, want read=%v write=%v (reason %q)",
					tc.mode, d.Read, d.Write, tc.wantRead, tc.wantWrite, d.Reason)
			}
			if tc.wantWrite && d.TTL <= 0 {
				t.Fatal("a writable decision must carry a positive TTL (07 §8.1)")
			}
		})
	}
}

// TestGateUnknownDirectiveResolvesAsDeny asserts the gate does not guess. A typo
// must not become caching (07 §6.2: "when classification is uncertain, the request
// is treated as ineligible").
func TestGateUnknownDirectiveResolvesAsDeny(t *testing.T) {
	for _, mode := range []string{"no-cache", "nocache", "bypass", "ALLOW", "yes"} {
		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: mode}
		if d := DefaultPolicy().Gate(GateInput{Request: req}); d.Eligible() {
			t.Fatalf("unrecognized mode %q was treated as eligible", mode)
		}
	}
}

// TestGateNonDeterminism is the 07 §4.3 rule: temperature > 0 is not cacheable
// without an explicit opt-in, and an ABSENT temperature is not an opt-in either —
// its contract default is 1.0 (05 §5.1), which is sampling.
func TestGateNonDeterminism(t *testing.T) {
	tests := []struct {
		name        string
		temperature *float64
		seed        *int64
		mode        Mode
		wantElig    bool
	}{
		{"temperature zero is provably deterministic", ptrFloat(0), nil, ModeDefault, true},
		{"temperature above zero is not cacheable by default", ptrFloat(0.7), nil, ModeDefault, false},
		{"temperature at the top of the range is not cacheable", ptrFloat(2), nil, ModeDefault, false},
		// The bug this guards: reading a nil *float64 as zero would cache sampled
		// generations for the majority of real traffic, since most callers set no
		// temperature at all.
		{"absent temperature is sampling, not determinism", nil, nil, ModeDefault, false},
		// A seed is the caller asking the provider for reproducible output
		// (05 §5.1), which is the same assertion `allow` makes.
		{"a seed asserts determinism", ptrFloat(0.7), ptrInt64(7), ModeDefault, true},
		{"a seed asserts determinism even with no temperature", nil, ptrInt64(7), ModeDefault, true},
		// The explicit opt-in of 07 §6.3.
		{"allow opts a sampled request in", ptrFloat(0.7), nil, ModeAllow, true},
		// deny always wins: making the cache more conservative is unconditional.
		{"deny beats determinism", ptrFloat(0), nil, ModeDeny, false},
		// The determinism rule gates the WRITE on refresh too: writing a sampled
		// generation would seed a future hit that defeats a future caller's intent.
		{"refresh does not smuggle a sampled write in", ptrFloat(0.7), nil, ModeRefresh, false},
		{"refresh writes a deterministic result", ptrFloat(0), nil, ModeRefresh, true},
		// And it gates the READ on readonly: a readonly caller would still be
		// served a possibly-sampled prior output.
		{"readonly does not serve a sampled entry", ptrFloat(0.7), nil, ModeReadOnly, false},
		{"readonly serves a deterministic entry", ptrFloat(0), nil, ModeReadOnly, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := simpleRequest()
			req.Temperature = tc.temperature
			req.Seed = tc.seed
			if tc.mode != ModeDefault {
				req.Cache = &canonical.CacheControl{Mode: string(tc.mode)}
			}
			d := DefaultPolicy().Gate(GateInput{Request: req})
			if d.Eligible() != tc.wantElig {
				t.Fatalf("eligible=%v, want %v (reason %q)", d.Eligible(), tc.wantElig, d.Reason)
			}
			if !tc.wantElig && tc.mode == ModeDefault && d.Reason != ReasonNonDeterministic {
				t.Fatalf("reason = %q, want %q", d.Reason, ReasonNonDeterministic)
			}
		})
	}
}

// TestGateSideEffectingTools covers the hard exclusion of 07 §6.2: "a cached 'yes,
// charge the card' is a financial incident."
func TestGateSideEffectingTools(t *testing.T) {
	withTools := func(names ...string) *canonical.Request {
		req := simpleRequest()
		for _, n := range names {
			req.Tools = append(req.Tools, canonical.Tool{
				Type: toolTypeFunction, Function: canonical.ToolFunction{Name: n},
			})
		}
		return req
	}

	t.Run("any declared tool is ineligible by default", func(t *testing.T) {
		d := DefaultPolicy().Gate(GateInput{Request: withTools("send_email")})
		if d.Eligible() {
			t.Fatal("an unclassified tool was treated as safe to cache")
		}
		if d.Reason != ReasonSideEffecting {
			t.Fatalf("reason = %q, want %q", d.Reason, ReasonSideEffecting)
		}
	})

	t.Run("a caller cannot opt past the floor", func(t *testing.T) {
		// 07 §6.3: `allow` "cannot override the correctness floor's hard
		// exclusions (side effects, residency)".
		req := withTools("charge_card")
		req.Cache = &canonical.CacheControl{Mode: string(ModeAllow)}
		if DefaultPolicy().Gate(GateInput{Request: req}).Eligible() {
			t.Fatal("cache: allow unlocked a side-effecting request")
		}
	})

	t.Run("an operator classification unlocks it", func(t *testing.T) {
		policy := DefaultPolicy()
		policy.ReadOnlyTools = []string{"lookup_docs", "search_kb"}
		if !policy.Gate(GateInput{Request: withTools("lookup_docs", "search_kb")}).Eligible() {
			t.Fatal("explicitly classified read-only tools were still refused")
		}
	})

	t.Run("one unclassified tool taints the request", func(t *testing.T) {
		// A partial classification is not a partial risk: the model can call the
		// unclassified tool.
		policy := DefaultPolicy()
		policy.ReadOnlyTools = []string{"lookup_docs"}
		if policy.Gate(GateInput{Request: withTools("lookup_docs", "charge_card")}).Eligible() {
			t.Fatal("a request mixing a classified and an unclassified tool was admitted")
		}
	})

	t.Run("tool_choice none forbids the call entirely", func(t *testing.T) {
		// The positive argument: with the model forbidden to call a tool, the
		// output cannot BE a tool call, so no side effect can be triggered.
		req := withTools("charge_card")
		req.ToolChoice = &canonical.ToolChoice{Mode: "none"}
		if !DefaultPolicy().Gate(GateInput{Request: req}).Eligible() {
			t.Fatal("tool_choice: none should be cacheable — no tool call can be emitted")
		}
	})
}

// TestGateFloorInputs covers the two exclusions the canonical request cannot
// express (07 §6.2, §11). A caller cannot clear either, because neither is a
// caller preference.
func TestGateFloorInputs(t *testing.T) {
	t.Run("non-persistable content is never stored or served", func(t *testing.T) {
		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeAllow)}
		d := DefaultPolicy().Gate(GateInput{Request: req, NonPersistable: true})
		if d.Eligible() {
			t.Fatal("non-persistable content reached the cache")
		}
		if d.Reason != ReasonNonPersistable {
			t.Fatalf("reason = %q, want %q", d.Reason, ReasonNonPersistable)
		}
	})

	t.Run("freshness-sensitive requests are refused", func(t *testing.T) {
		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeAllow)}
		d := DefaultPolicy().Gate(GateInput{Request: req, RequiresFreshness: true})
		if d.Eligible() {
			t.Fatal("a freshness-sensitive request reached the cache")
		}
		if d.Reason != ReasonNeedsFreshness {
			t.Fatalf("reason = %q, want %q", d.Reason, ReasonNeedsFreshness)
		}
	})
}

// TestGateKillSwitchAndDegenerateInputs asserts the gate refuses rather than
// faults.
func TestGateKillSwitchAndDegenerateInputs(t *testing.T) {
	disabled := DefaultPolicy()
	disabled.Enabled = false
	if d := disabled.Gate(GateInput{Request: simpleRequest()}); d.Eligible() || d.Reason != ReasonDisabled {
		t.Fatalf("kill switch not honored: %+v", d)
	}

	if d := DefaultPolicy().Gate(GateInput{Request: nil}); d.Eligible() || d.Reason != ReasonNoRequest {
		t.Fatalf("nil request: %+v", d)
	}

	empty := simpleRequest()
	empty.Messages = nil
	if d := DefaultPolicy().Gate(GateInput{Request: empty}); d.Eligible() || d.Reason != ReasonNoMessages {
		t.Fatalf("empty messages: %+v", d)
	}
}

// TestGateTTLOnlyEverShortens is the 07 §8.1 rule: the effective TTL is the
// minimum of the platform default, the platform ceiling, and the per-request
// directive. A caller cannot extend an entry's life past the platform's ceiling,
// because the ceiling is a promise made to someone else (07 §8.4).
func TestGateTTLOnlyEverShortens(t *testing.T) {
	policy := DefaultPolicy()
	policy.DefaultTTL = 10 * time.Minute
	policy.MaxTTL = time.Hour

	tests := []struct {
		name       string
		ttlSeconds int
		want       time.Duration
	}{
		{"no directive uses the platform default", 0, 10 * time.Minute},
		{"a shorter request TTL is honored", 30, 30 * time.Second},
		{"a longer request TTL is clamped to the default", 3600, 10 * time.Minute},
		{"a request TTL past the ceiling is clamped", 86400, 10 * time.Minute},
		{"a negative TTL is ignored rather than trusted", -5, 10 * time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := simpleRequest()
			if tc.ttlSeconds != 0 {
				req.Cache = &canonical.CacheControl{TTLSeconds: tc.ttlSeconds}
			}
			if got := policy.Gate(GateInput{Request: req}).TTL; got != tc.want {
				t.Fatalf("TTL = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("the default is itself capped by the ceiling", func(t *testing.T) {
		// A misconfiguration that sets the default above the ceiling must resolve
		// to the ceiling, not to the default.
		p := DefaultPolicy()
		p.DefaultTTL = 48 * time.Hour
		p.MaxTTL = time.Hour
		if got := p.Gate(GateInput{Request: simpleRequest()}).TTL; got != time.Hour {
			t.Fatalf("TTL = %v, want the ceiling %v", got, time.Hour)
		}
	})
}

// TestZeroPolicyIsSafe asserts a zero-valued Policy does not silently write
// entries with no staleness bound.
func TestZeroPolicyIsSafe(t *testing.T) {
	var p Policy
	// Enabled defaults to false in a zero Policy, which is the safe direction:
	// caching off is a cost outcome, never a correctness one.
	if p.Gate(GateInput{Request: simpleRequest()}).Eligible() {
		t.Fatal("a zero Policy enabled caching")
	}

	p.Enabled = true
	d := p.Gate(GateInput{Request: simpleRequest()})
	if !d.Eligible() {
		t.Fatalf("an enabled zero Policy refused a safe request: %q", d.Reason)
	}
	if d.TTL != DefaultTTL {
		t.Fatalf("TTL = %v, want the filled-in default %v", d.TTL, DefaultTTL)
	}
}
