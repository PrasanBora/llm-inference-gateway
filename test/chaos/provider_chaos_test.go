package chaos_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// Rung eight: the providers (04 §9.6).
//
// 04 §9.7 leaves this row's open/closed cell as "(designed)" rather than naming a
// posture, and internal/degrade repeats the reason: absorbing provider failure is
// not a degradation OF the gateway, it is what the gateway is FOR. So the bar here
// is higher than "does not crash". Two properties carry the whole value
// proposition, and both are about what the CALLER sees:
//
//   - While any candidate can serve, the outage is invisible. Not "handled" —
//     invisible. A caller who has to know a provider is down has not been given
//     anything the direct integration did not already offer.
//   - When no candidate can serve, the caller gets ONE normalized error and never
//     a vendor's own. Leaking upstream text is a correctness and a security
//     failure at once: it breaks the promise that callers never learn which vendor
//     backs a model (05 §6.1), and provider error bodies can echo prompt content
//     or a credential (14 §6, §7). The mock plants UpstreamDetail in every error
//     body precisely so that leak is assertable rather than assumed.

// upstreamDetailLeaked reports whether a vendor's own error text reached the
// caller's bytes.
//
// It checks the RAW body rather than the decoded message: an error string can be
// smuggled into any field, and a decoded struct has already discarded whatever did
// not fit the canonical schema.
func upstreamDetailLeaked(body string) bool {
	return strings.Contains(body, mockprovider.UpstreamDetail)
}

// TestASingleProviderOutageIsAbsorbedInvisibly is the core value proposition,
// checked at the surface the caller actually sees.
//
// internal/ingress already proves the failover mechanics. What this adds is the
// CONFIDENTIALITY half: a transparently-absorbed outage must be transparent in the
// bytes too. A gateway that failed over correctly but attached the primary's 500
// body to the successful response would have leaked upstream detail into a 200,
// which no error-path test would ever look at.
func TestASingleProviderOutageIsAbsorbedInvisibly(t *testing.T) {
	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError

	r := h.post(t, plainBody)
	resp := mustServe(t, r,
		"a healthy secondary means the caller should see no error at all (04 §9.6)")

	if servedByProvider(resp) != secondaryProvider {
		t.Fatalf("served_by = %q, want %q — the failover did not happen",
			servedByProvider(resp), secondaryProvider)
	}
	if got := content(t, resp); got != h.secondary.Text {
		t.Errorf("content = %q, want the secondary's answer %q", got, h.secondary.Text)
	}
	if len(resp.Gateway.Attempts) < 2 {
		t.Errorf("attempts = %d, want >= 2 so the absorbed outage is auditable (11 §10)",
			len(resp.Gateway.Attempts))
	}
	if resp.Gateway.Failover == nil || !resp.Gateway.Failover.Occurred {
		t.Error("gateway.failover does not report the switch that occurred; the caller " +
			"saw nothing, so this block is the only place an operator can learn it happened")
	}
	if upstreamDetailLeaked(r.raw) {
		t.Errorf("the primary's own error text reached the caller inside a SUCCESSFUL "+
			"response; a provider error body can echo prompt content or a credential "+
			"(14 §6, §7). Body: %s", r.raw)
	}
}

// TestEveryProviderDownProducesExactlyOneNormalizedError is the exhausted case.
//
// It asserts four things that a partly-correct implementation splits apart:
//
//  1. ONE error. Not a 200 with an empty body, not two errors, not a stream that
//     opened and immediately failed. The candidate plan being exhausted is a
//     single terminal outcome and must look like one.
//  2. It is NORMALIZED — provider_unavailable, 503 — regardless of which vendor
//     dialect produced it. 05 §8.3 collapses every upstream 5xx into this code
//     because the caller's correct action is identical for all of them.
//  3. It is RETRYABLE, and says so. The condition is transient by construction,
//     and a caller who cannot tell "retry" from "stop" either hammers a dead
//     provider or gives up on a recoverable one.
//  4. NO vendor error text is in the bytes.
func TestEveryProviderDownProducesExactlyOneNormalizedError(t *testing.T) {
	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError
	h.secondary.DefaultBehavior = mockprovider.BehaviorServerError

	r := h.post(t, plainBody)

	if r.status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 once every candidate is exhausted (11 §11); body: %s",
			r.status, r.raw)
	}
	if r.err == nil {
		t.Fatalf("no canonical error object in the body: %s", r.raw)
	}
	if r.err.Code != canonical.CodeProviderUnavailable {
		t.Errorf("code = %q, want provider_unavailable — the caller's action is the same "+
			"whichever vendor failed, so the code must be too (05 §8.3)", r.err.Code)
	}
	if !r.err.Retryable {
		t.Error("a total provider outage must be marked retryable; it is transient by " +
			"construction and a caller told otherwise gives up on a recoverable condition")
	}
	if r.err.RequestID == "" {
		t.Error("the error carries no request_id, so a caller cannot cite it in a ticket")
	}

	if upstreamDetailLeaked(r.raw) {
		t.Errorf("a vendor's own error text leaked to the caller. Body: %s", r.raw)
	}
	// The attempt trail in provider_context is DELIBERATELY caller-visible
	// (05 §8.1, non-contractual debugging detail), so the assertion is precisely
	// about the vendor's prose, not about naming which targets were tried.
	if r.err.ProviderContext == nil || len(r.err.ProviderContext.Attempts) == 0 {
		t.Error("the exhausted error carries no attempt trail; 11 §10 requires the full " +
			"account of everything that was tried, and a failed walk is exactly when a " +
			"caller needs it")
	}
	if strings.Count(r.raw, `"code"`) != 1 {
		t.Errorf("the body contains %d error codes; exhausting the plan is ONE terminal "+
			"outcome and must be reported once. Body: %s", strings.Count(r.raw, `"code"`), r.raw)
	}
}

// streamBody is a streaming request every candidate can serve.
const streamBody = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],"stream":true}`

// TestAStreamFailsOverTransparentlyBeforeTheFirstByte is the streaming half of
// rung eight, in the window where transparency is still possible.
//
// 10 §7.2 defines that window precisely: before the first `delta`, "no promise has
// been made to the caller", so the gateway restarts against the next candidate and
// the client still sees a single clean stream. After it, splicing two generations
// is a correctness violation. The pre-first-byte case is the one that must be
// INVISIBLE, and invisibility is a claim about the bytes: one terminal `done`, one
// coherent answer, and none of the dead provider's error text anywhere in the
// frames.
func TestAStreamFailsOverTransparentlyBeforeTheFirstByte(t *testing.T) {
	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError

	events := h.postStream(t, streamBody)
	text, terminals := assembleStream(t, events)

	if len(terminals) != 1 || terminals[0] != string(canonical.EventDone) {
		t.Fatalf("terminal events = %v, want exactly one done — a failure before the "+
			"first delta is still transparently recoverable (10 §7.2)", terminals)
	}
	if text != h.secondary.Text {
		t.Errorf("assembled stream = %q, want the secondary's answer %q — and it must be "+
			"ONE generation, not two spliced together", text, h.secondary.Text)
	}
	for _, e := range events {
		if upstreamDetailLeaked(e.Data) {
			t.Fatalf("the dead provider's error text was streamed to the caller: %s", e.Data)
		}
	}
}

// TestAStreamExhaustingEveryCandidateNeverClaimsSuccess is the streaming
// exhaustion.
//
// The one thing that must never happen is a `done`. `done` means "clean
// termination, here is the authoritative usage" (10 §2.2), so emitting it for a
// stream that produced nothing tells the caller an empty answer was the complete
// answer — the same class of silent-wrong-answer failure as a fabricated cache
// hit, and just as invisible to a client that branches on the terminal event.
//
// The HTTP status is deliberately NOT pinned, and the reason is a real asymmetry
// this test surfaced. Whether the caller gets a 503 or a 200 carrying an in-band
// `error` frame depends on which adapter happens to be reached last: the OpenAI
// adapter validates the upstream status inside Stream and returns an error, while
// the Anthropic adapter returns the SDK's lazily-opening stream and the failure
// only surfaces on the first read. So the same total outage produces a different
// caller-visible status depending on the SHAPE of the candidate plan. Both endings
// are legitimate under 10 §5 — `delivered_content: false` is documented as "a
// clean failure (nothing was shown yet — safe to retry the whole request)" — so
// this test asserts the invariant that holds either way, and logs which ending it
// got so the asymmetry is visible rather than silently normalized.
func TestAStreamExhaustingEveryCandidateNeverClaimsSuccess(t *testing.T) {
	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError
	h.secondary.DefaultBehavior = mockprovider.BehaviorServerError

	r := h.post(t, streamBody)
	if upstreamDetailLeaked(r.raw) {
		t.Errorf("a vendor's error text leaked on the streaming path. Body: %s", r.raw)
	}

	if r.status != http.StatusOK {
		t.Logf("ending: HTTP %d before the stream opened", r.status)
		if r.status != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (%s)", r.status, errText(r))
		}
		if r.err == nil || r.err.Code != canonical.CodeProviderUnavailable {
			t.Errorf("code = %v, want provider_unavailable", r.err)
		}
		if ct := r.header.Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
			t.Errorf("content-type = %q on a stream that never opened", ct)
		}
		return
	}

	t.Log("ending: HTTP 200 with the failure in band as a terminal error frame")
	events := readSSE(t, strings.NewReader(r.raw))
	text, terminals := assembleStream(t, events)

	if len(terminals) != 1 {
		t.Fatalf("terminal events = %v, want exactly one — 10 §2.2 allows done OR error, "+
			"never both and never neither", terminals)
	}
	if terminals[0] != string(canonical.EventError) {
		t.Fatalf("the stream terminated with %q after every candidate failed; `done` "+
			"tells the caller an empty answer was the COMPLETE answer", terminals[0])
	}
	if text != "" {
		t.Errorf("the failed stream delivered content %q; nothing was generated", text)
	}

	ev := terminalError(t, events)
	if ev.Error.DeliveredContent {
		t.Error("delivered_content = true on a stream that emitted no delta; the flag is " +
			"what tells a caller whether retrying the whole request is safe (10 §5, §7.2), " +
			"and a false positive turns a recoverable failure into an unrecoverable one")
	}
	if !ev.Error.Retryable {
		t.Error("retryable = false on a pre-content total outage; nothing was shown, so " +
			"the whole request is safe to retry (10 §7.2)")
	}
	if ev.Error.Type != canonical.CodeProviderUnavailable {
		t.Errorf("error type = %q, want provider_unavailable", ev.Error.Type)
	}
	if events[len(events)-1].Data != "[DONE]" {
		t.Error("the failed stream is missing the [DONE] sentinel (05 §7.1); a client " +
			"waiting for it hangs until its own timeout")
	}
}

// terminalError extracts the stream's terminal error frame.
func terminalError(t *testing.T, events []sseEvent) canonical.ErrorEvent {
	t.Helper()
	for _, e := range events {
		if e.Name != string(canonical.EventError) {
			continue
		}
		var ev canonical.ErrorEvent
		if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
			t.Fatalf("decode terminal error: %v", err)
		}
		return ev
	}
	t.Fatalf("no terminal error event in %d events", len(events))
	return canonical.ErrorEvent{}
}

// TestAStreamsFailoverIsAuditable is 04 §9.7's surfacing requirement for the
// provider rung, on the streaming path.
//
// Every other rung in the ladder is surfaced by a metric or a `degradations`
// entry. The provider rung's row names something different — the `attempts`
// history — because absorbing a provider outage is transparent BY DESIGN, so the
// attempt trail is the only place the absorption is recorded. If it is empty, a
// fleet can fail over on every request all week and no dashboard, trace, or
// support ticket can show it: the caller saw a normal answer, and the gateway kept
// no account of what it cost to produce one.
func TestAStreamsFailoverIsAuditable(t *testing.T) {

	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError

	events := h.postStream(t, streamBody)

	var open canonical.OpenEvent
	var done canonical.DoneEvent
	for _, e := range events {
		switch e.Name {
		case string(canonical.EventOpen):
			if err := json.Unmarshal([]byte(e.Data), &open); err != nil {
				t.Fatalf("decode open: %v", err)
			}
		case string(canonical.EventDone):
			if err := json.Unmarshal([]byte(e.Data), &done); err != nil {
				t.Fatalf("decode done: %v", err)
			}
		}
	}

	if open.Model != secondaryModel {
		t.Errorf("open.model = %q, want %q — 10 §2.2 makes the open event carry the "+
			"model routing actually selected", open.Model, secondaryModel)
	}
	if done.Gateway == nil || done.Gateway.ServedBy == nil {
		t.Fatalf("done carries no served_by; the caller cannot tell what answered")
	}
	if done.Gateway.ServedBy.Provider != secondaryProvider {
		t.Errorf("served_by.provider = %q, want %q",
			done.Gateway.ServedBy.Provider, secondaryProvider)
	}
	if len(done.Gateway.Attempts) < 2 {
		t.Errorf("attempts = %d, want >= 2 — the attempt history IS this rung's "+
			"surfacing mechanism (04 §9.7, 11 §10), and an absorbed outage nobody "+
			"recorded is an outage nobody can bill, alert on, or explain",
			len(done.Gateway.Attempts))
	}
}

// TestARejectedProviderCredentialNeverBecomesTheCallersAuthProblem is the
// observable half of rung seven, the secrets rung (04 §9.5).
//
// There is no secret-manager seam in this build — provider credentials are handed
// to the adapters at construction — so the TTL-expiry mechanics of §9.5 have
// nothing to exercise. What IS live is the rung's consequence: a provider that
// rejects the gateway's credential, and what the caller is told about it.
//
// Two properties, and the second is a deliberate divergence worth naming:
//
//   - The caller must never receive 401. Their own credential was fine; a bad
//     GATEWAY credential surfaced as the caller's auth failure sends them chasing
//     a key that was never the problem, and the real defect goes unreported.
//   - It is NOT failed over. 04 §9.5 says routing "naturally steers away from the
//     failing provider", but 11 §4.1 overrides that for credentials specifically
//     and argues why: "an auth failure against a provider is a GATEWAY
//     CONFIGURATION defect, not a per-request condition. Masking it by silently
//     succeeding on another provider's key hides a real operational bug." The more
//     specific spec wins, and this test pins the shipped behaviour rather than the
//     looser sentence — silent credential-shopping is exactly what would make an
//     expired key invisible until every provider had one.
func TestARejectedProviderCredentialNeverBecomesTheCallersAuthProblem(t *testing.T) {
	h := serve(t, withoutCache())
	h.primary.DefaultBehavior = mockprovider.BehaviorUnauthorized

	r := h.post(t, plainBody)

	if r.status == http.StatusUnauthorized {
		t.Fatalf("the gateway returned 401 for a rejected PROVIDER credential; the " +
			"caller's own key was valid and they will now go debug it instead of the " +
			"operator debugging the real one")
	}
	if r.status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", r.status, errText(r))
	}
	if r.err == nil || r.err.Code != canonical.CodeInternal {
		t.Errorf("code = %v, want internal", r.err)
	}
	if r.err.Retryable {
		t.Error("a bad gateway credential is not retryable; nothing about retrying " +
			"fixes a credential, and retrying an auth failure can lock the account")
	}
	if upstreamDetailLeaked(r.raw) {
		t.Errorf("the provider's auth-error body reached the caller. Body: %s", r.raw)
	}
	if got := h.secondary.Requests(); got != 0 {
		t.Errorf("the secondary was called %d times after the primary rejected the "+
			"gateway's credential; succeeding on another provider's key would hide a "+
			"real configuration defect until every key had expired (11 §4.1)", got)
	}

	// The rejection is per-attempt, not latched. An operator who fixes the
	// credential must get service back on the next request — a gateway that stayed
	// broken until a restart would turn a two-minute fix into a deploy.
	h.primary.DefaultBehavior = mockprovider.BehaviorOK
	resp := mustServe(t, h.post(t, plainBody),
		"traffic must resume the moment the credential works again")
	if servedByProvider(resp) != primaryProvider {
		t.Errorf("served_by = %q, want %q", servedByProvider(resp), primaryProvider)
	}
}
