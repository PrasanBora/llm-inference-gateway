# Writing and Certifying a Provider Adapter

This is the project's deliberately cheap contribution surface. Adding provider
N+1 is meant to be bounded, mechanical work — one package, one entry in a
registry, one entry in a test file — and the conformance suite is what makes that
claim true rather than aspirational.

> **An adapter that passes conformance is by definition swappable**, because
> conformance is exactly the set of promises the canonical contract makes.
> New providers do not get to define new behavior. They get to satisfy the
> existing contract.

Read [CONTRIBUTING.md](../CONTRIBUTING.md) first — it covers the project's rules
and has the short version of this document. This is the long version, in the
order you will actually do the work.

## Contents

1. [What you are implementing](#1-what-you-are-implementing)
2. [The package layout](#2-the-package-layout)
3. [The order to build it in](#3-the-order-to-build-it-in)
4. [The conformance suite](#4-the-conformance-suite)
5. [The traps](#5-the-traps)
6. [Checklist](#6-checklist)

---

## 1. What you are implementing

The seam is [`internal/provider/adapter.go`](../internal/provider/adapter.go), and
it is four methods:

```go
type Adapter interface {
    Name() string
    DeclareCapabilities() []canonical.ModelCapabilities
    Complete(ctx context.Context, req *canonical.Request, target Target) (*canonical.Response, error)
    Stream(ctx context.Context, req *canonical.Request, target Target) (Stream, error)
}
```

plus the stream your `Stream` returns:

```go
type Stream interface {
    Next() bool          // advance; false when exhausted or failed
    Event() Event        // the event Next just advanced to
    Err() error          // terminal error, or nil for a clean end
    Close() error        // release the connection AND cancel the generation
}
```

The design document ([06 §4.1](06-provider-abstraction.md)) decomposes an adapter
into six responsibilities. Four of the six take or return a *vendor* type, which
cannot appear in a shared Go interface without erasing it to `any` and destroying
the type safety the seam exists to provide. So the cross-adapter interface exposes
the two vendor-free outcomes, and each adapter package implements the six as
named, separately-testable package functions:

| Responsibility | How it appears | The correctness stake |
|---|---|---|
| `declare_capabilities` | `(*Adapter).DeclareCapabilities` | Routing filters on this. Overstating support routes requests to a target that cannot serve them. |
| `translate_request` | `TranslateRequest` | Canonical → vendor. Must not mutate the canonical request. |
| `translate_response` | `TranslateResponse` | Vendor → canonical. Must not fabricate what the vendor did not send. |
| `translate_stream` | the unexported `stream` type in `stream.go` | Must be genuinely incremental. Buffering to fake it destroys time-to-first-token. |
| `classify_error` | `ClassifyError` (+ an unexported `classifyStatus`) | Must not misclassify retryable vs terminal. |
| `report_usage` | `ReportUsage` | Provider-reported counts only. An estimate must never be presented as provider-reported. |

### The three rules

**A vendor type never escapes the package.** Not a provider name, not a field
name, not a stop-reason spelling. If a reviewer finds one outside an adapter,
that is a defect regardless of behavior, because it is a future migration break.
The conformance suite enforces this mechanically by serializing every canonical
artifact you produce and grepping it for a curated vendor vocabulary.

**An adapter classifies; it does not decide.** `ClassifyError` turns a
`429 + Retry-After` into `rate_limited`. Whether to retry, fail over, or trip the
breaker is the shared reliability layer's decision, read off your classification.
Do not add retry logic — **including by leaving a vendor SDK's built-in retries
enabled.** The Anthropic adapter pins `option.WithMaxRetries(0)` for exactly this
reason. Conformance measures this: it asserts that one canonical request produces
**exactly one** upstream call.

**A declared capability is a promise.** If your provider *rejects* a parameter
rather than ignoring it, declare that capability `false` and let the gateway
return `capability_unsupported`. Both directions are enforced: a `true`
declaration must mean the request is served, and a `false` declaration must mean
an explicit typed error. Silently dropping a caller's parameter changes the
answer they get without telling them.

---

## 2. The package layout

Three worked examples exist, and they differ usefully:

| | [`anthropic/`](../internal/provider/anthropic/) | [`openai/`](../internal/provider/openai/) | [`gemini/`](../internal/provider/gemini/) |
|---|---|---|---|
| HTTP | vendor SDK (`anthropic-sdk-go`) | hand-rolled `net/http` | hand-rolled `net/http` |
| Files | `adapter.go`, `stream.go` | `adapter.go`, `stream.go`, `wire.go` | `adapter.go`, `stream.go`, `wire.go`, `schema.go` |
| System prompt | top-level `system` field | `system` message role | `systemInstruction` object |
| `sampling_params` | **false** — the models reject it | true | true |
| SSE framing | the SDK's own | `internal/provider/sse` | `internal/provider/sse` |

**Copy `openai/` if your provider is an OpenAI-compatible HTTP API. Copy
`gemini/` if it is not. Copy `anthropic/` only if you are using a vendor SDK.**
Hand-rolled is the better default: it keeps the wire types in `wire.go` where you
can see exactly what leaves the process, and it removes the risk of an SDK
retrying behind your back.

### What each file holds

**`adapter.go`** — everything except streaming.

```go
const ProviderName = "yourprovider"

type Adapter struct { /* unexported: http client, key, base URL, models */ }
type Option func(*Adapter)

func WithAPIKey(k string) Option
func WithBaseURL(u string) Option      // API ROOT; you append the version path
func WithHTTPClient(c *http.Client) Option
func New(opts ...Option) *Adapter

func (a *Adapter) Name() string
func (a *Adapter) DeclareCapabilities() []canonical.ModelCapabilities
func (a *Adapter) Complete(...) (*canonical.Response, error)
func (a *Adapter) Stream(...) (provider.Stream, error)

func TranslateRequest(req *canonical.Request, target provider.Target,
                      mc canonical.ModelCapabilities) (*yourRequest, error)
func TranslateResponse(resp *yourResponse, req *canonical.Request,
                       target provider.Target) (*canonical.Response, error)
func TranslateFinishReason(reason string, ...) canonical.FinishReason
func ReportUsage(u *yourUsage) canonical.Usage
func ClassifyError(ctx context.Context, err error) *canonical.Error
```

The `Translate*` and `ReportUsage` functions are exported but take unexported
wire types, so they are callable only from the package and its tests. That is
deliberate — exporting them documents the six responsibilities without widening
the seam.

`WithBaseURL` takes the API **root**, not a full endpoint. Every adapter appends
its own pinned version path (`/v1/messages`, `/v1/chat/completions`,
`/v1beta/models/{model}:{action}`), which is what lets one mock base URL serve
all three adapters at once.

**`wire.go`** — the vendor request/response structs with their JSON tags. Nothing
canonical in here. Nothing from here leaves the package.

**`stream.go`** — an unexported `stream` type implementing `provider.Stream`.
Document the upstream→canonical event mapping as a table in the doc comment; the
existing three all do, and it is the first thing a reviewer reads.

**`schema.go`** — only if your provider accepts a restricted JSON Schema dialect.
Gemini has one because it rejects 13 structural keywords (`$ref`, `allOf`,
`oneOf`, `additionalProperties`, …); `SanitizeSchema` rejects the ones that
change meaning and drops the ones that are merely cosmetic.

---

## 3. The order to build it in

Do these in order. Each step is testable before the next one exists, and the
conformance suite will tell you which one you got wrong.

### Step 1 — Teach the mock provider your wire format

Before any adapter code. [`test/mockprovider/`](../test/mockprovider/) is a
deterministic upstream that speaks all three wire formats from one server; add a
fourth file next to `anthropic.go`, `openai.go`, `gemini.go`, and register your
route in `mock.go`'s `Handler()`:

```go
mux.HandleFunc("POST /v1/your/path", s.handleYourEndpoint)
```

Your handler must honor every `Behavior` the suite drives, because the suite
selects them by setting `mock.DefaultBehavior`:

| Behavior | What your handler must do |
|---|---|
| `BehaviorOK` (`""`) | Normal completion of `s.Text`, finish naturally |
| `BehaviorRateLimited` (`"429"`) | 429, with a `Retry-After` header |
| `BehaviorServerError` (`"500"`) | 500 |
| `BehaviorOverloaded` (`"529"`) | Whatever status your vendor uses for saturation |
| `BehaviorBadRequest` (`"400"`) | 400 |
| `BehaviorUnauthorized` (`"401"`) | 401 |
| `BehaviorSlow` | Delay by `s.SlowDelay`, then respond |
| `BehaviorStall` | Emit one delta, then hold the connection open until its context ends |
| `BehaviorTruncate` | Emit deltas, then close mid-stream with no terminal frame |
| `BehaviorToolCall` | A tool-call response instead of text |
| `BehaviorMaxTokens` | Finish with your vendor's output-limit stop reason |
| `BehaviorRefusal` | Finish with your vendor's safety stop reason |
| `BehaviorUnknownStop` | Finish with `mockprovider.UnknownStopReason` in your vendor's spelling |
| `BehaviorPromptBlocked` | 200 with a pre-generation safety block, if your vendor has that shape |

Every error body must contain `mockprovider.UpstreamDetail`, so the suite can
assert it never reaches a caller. Increment `s.requests` and `s.cancellations`
the way the existing handlers do — `Requests()` and `Cancellations()` are how the
one-attempt and cancellation checks are measured.

### Step 2 — `DeclareCapabilities`

Write this before anything that uses it, because the capability gate is the first
thing `TranslateRequest` runs and because a wrong declaration is the most
expensive mistake in the package.

```go
canonical.ModelCapabilities{
    Provider: ProviderName,           // must equal Name()
    Model:    "your-model-id",
    Capabilities: map[canonical.Capability]bool{
        canonical.CapStreaming:         true,
        canonical.CapTools:             true,
        canonical.CapParallelToolCalls: false,
        canonical.CapJSONMode:          true,
        canonical.CapJSONSchema:        true,
        canonical.CapVision:            true,
        canonical.CapAudioInput:        false,
        canonical.CapSeed:              false,
        canonical.CapPromptCaching:     true,
        canonical.CapLogprobs:          false,
        canonical.CapSamplingParams:    true,
    },
    SystemPromptStyle: canonical.SystemAsMessageRole,  // or TopLevelParam / Instruction
    MaxContextTokens:  400_000,
    MaxOutputTokens:   128_000,
    MaxStopSequences:  4,
}
```

Declare **every** capability explicitly, including the false ones. A map lookup
of an absent key returns `false`, so an omitted capability is silently
unsupported — which is the safe direction, but it hides the fact that you
considered it. All three existing adapters list the false ones with a comment
explaining why.

Conformance rejects: a provider name that does not match `Name()`, an unknown
`SystemPromptStyle`, `CapStreaming: false`, a zero `MaxContextTokens` or
`MaxOutputTokens`, and a zero `MaxStopSequences`.

### Step 3 — `TranslateRequest` and `Complete`

Start `TranslateRequest` with the capability gate. Every existing adapter does,
and it is what turns an unsupported parameter into a typed error rather than a
vendor 400:

```go
if missing := canonical.Missing(mc, req); len(missing) > 0 {
    return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
        "model %q does not support the required capabilities: %v", target.Model, missing)
}
```

The error message **must name the missing capability** — conformance asserts the
string contains it, because "unsupported" without saying what is a support
ticket, not an error message.

Then:

- Lift the system prompt into whatever shape your provider uses. Multiple system
  messages concatenate in order.
- Translate content parts. An unknown part type is
  `capability_unsupported`, never a silent drop.
- Translate tools into your provider's dialect, keeping the JSON Schema intact —
  conformance checks that the schema's `properties` survived, not just the name.
- Translate tool results. This is where providers diverge most: a dedicated role
  correlated by id, a result block inside a user turn, or a response part keyed by
  function *name* with no id in the protocol at all. If your provider is the
  third kind, you must recover the name from the conversation.
- Clamp `max_tokens` down to `mc.MaxOutputTokens` rather than letting the
  provider reject it.
- Reject a `stop` list longer than `mc.MaxStopSequences` with `invalid_request`.
- Apply the escape hatch last:
  `if raw, ok := req.ProviderOptions[ProviderName]; ok { json.Unmarshal(raw, params) }`.

`Complete` is then three lines: translate, call, translate back (or classify the
error). Exactly one HTTP call. No loop.

### Step 4 — `TranslateResponse`, `TranslateFinishReason`, `ReportUsage`

Three rules that conformance checks directly:

- **Leave `Response.ID` empty.** It is gateway-issued; ingress overwrites
  whatever you write. A provider id there is dead weight that looks
  authoritative. (The provider's own message id is genuinely useful and the
  canonical response has nowhere to put it — all three adapters record that as a
  known gap rather than smuggling it into a contract field.)
- **`Response.Model` echoes `req.Model.Logical`.** Never the concrete model.
- **`Object` is `"chat.completion"`.**

`Message.Content` is a `*string` and must be `nil` when the model chose to call a
tool instead of speaking. Tool-call `Arguments` is always a JSON **string**, even
if your provider sends an object — marshal it.

`TranslateFinishReason` maps your vendor's stop vocabulary into the closed
canonical set of five. The case that matters most is the **unrecognized** one: a
provider can add a stop reason at any time, and passing an unknown vendor string
through breaks every caller that branches on `finish_reason`. Pick a member;
which one is a judgment call, leaving the set is not.

`ReportUsage` reads provider-reported counts and nothing else. Compute
`TotalTokens` locally only when the provider does not send one — both the OpenAI
and Gemini adapters do exactly that, falling back to `prompt + completion` when
the upstream total is zero.

### Step 5 — `Stream`

Write the doc comment first, as an upstream→canonical mapping table. Then:

- **Use [`internal/provider/sse`](../internal/provider/sse/sse.go)** unless a
  vendor SDK already frames for you. `sse.NewDecoder(body)` gives you
  `Next()` / `Frame()` / `Err()`, where `Frame` is `{Event, Data}` with data
  lines joined by newline. It skips comment and keep-alive lines, ignores `id`
  and `retry` fields, caps a frame at 1 MiB, and drops a partial frame at EOF.
- **Emit exactly one `open`, first.** Carry the concrete model on it if you know
  it; ingress will emit its own authoritative `open` and suppress yours, but the
  contract still requires the shape.
- **Emit `usage` as soon as the provider reports prompt tokens**, not only at the
  end. A stream cancelled before any output has still consumed its full input,
  and cancellation does not make already-generated tokens free. Without an early
  usage event the metering path settles a cancelled stream at zero and the spend
  silently disappears.
- **Emit exactly one terminal event**, `done` or `error`, and nothing after it.
- **A stream that ends without a terminal signal is an `error`**, not a `done`.
  Claiming `done` there tells the caller a cut-off answer was complete — the
  degradation nobody notices for days.
- **Check `ctx.Err()` between frames**, so a client disconnect stops the pump
  promptly rather than after the next token happens to arrive.

Tool-call deltas: the `id` and `name` arrive **once, on the first fragment for
that index**; later fragments carry only `arguments_delta`. If your provider
delivers whole function calls rather than fragments, emit one
`tool_call.delta` carrying id, name, and the entire arguments at once — that is
what the Gemini adapter does, and it is conforming. The suite deliberately does
**not** assert a fragment count; it asserts the fragments concatenate to valid
JSON.

Getting usage on a stream often needs an opt-in you must set at translate time.
The OpenAI adapter sets `stream_options.include_usage: true`; the Gemini adapter
appends `?alt=sse` to the URL (without it the endpoint returns a JSON array, not
SSE). Find your provider's equivalent before you conclude usage is unavailable.

`Close()` must cancel the generation, not merely close the body. The OpenAI and
Gemini adapters hold a `context.CancelFunc` from a `context.WithCancel` created
in `Stream`, and `Close` calls `cancel()` *then* closes the body. Closing the
body alone is not enough when the request context is still live — and conformance
has a subtest for exactly that case.

### Step 6 — `ClassifyError`

Split it the way all three do: `ClassifyError(ctx, err)` handles transport and
context; an unexported `classifyStatus` handles HTTP status.

```go
func ClassifyError(ctx context.Context, err error) *canonical.Error {
    if err == nil { return nil }
    if ctxErr := ctx.Err(); ctxErr != nil {
        switch ctxErr {
        case context.DeadlineExceeded:
            return canonical.Wrap(canonical.CodeTimeout, err, "request deadline exceeded while calling the provider")
        case context.Canceled:
            return canonical.Wrap(canonical.CodeInternal, err, "request was cancelled")
        }
    }
    return canonical.Wrap(canonical.CodeProviderUnavailable, err, "provider %q is unreachable", ProviderName)
}
```

The status mapping the three adapters agree on:

| Upstream | Canonical | Why |
|---|---|---|
| 400 / 404 / 422 | `invalid_request` | Retrying unchanged fails again, and it must not be failed over — that burns spend on a request no provider can serve. |
| **401 / 403** | **`internal`** | This is the *gateway's* provider credential, not the caller's. Surfacing their own 401 sends them chasing a key that is not the problem. |
| 413 | `invalid_request` | |
| 429 | `rate_limited`, with a retry-after | |
| 408 / 504 | `timeout` | |
| ≥ 500 | `provider_unavailable` | Including whatever non-standard saturation status your vendor uses. |
| anything else | `internal` | |

Attach `ProviderContext` on every classified response so an operator can see the
upstream status:

```go
ce.ProviderContext = &canonical.ProviderContext{
    Attempts: []canonical.AttemptError{{
        Provider: ProviderName, ErrorClass: errorClass(status), UpstreamStatus: status,
    }},
}
```

Never put the upstream body in the caller-visible `Message` — it can echo prompt
content or a credential. Wrap it as the cause, which reaches server logs and not
the wire.

Body-based special cases are allowed where the status alone is ambiguous. OpenAI
maps `429 + insufficient_quota` to `internal` (the gateway's account is out of
credit; retrying will never help) and Gemini maps
`400 + FAILED_PRECONDITION` to `internal` (the gateway's project is not
configured). Both are the same judgment: distinguish "your request is wrong" from
"our account is wrong", because only one of them is the caller's problem.

### Step 7 — Register the adapter

Two places.

`cmd/gateway/main.go`, in `buildRegistry`'s type switch:

```go
case yourprovider.ProviderName:
    key := p.ResolveAPIKey()
    if key == "" && p.BaseURL == "" {
        return nil, fmt.Errorf(
            "provider %q: no credential found in env %q and no base_url override set",
            name, p.APIKeyEnv)
    }
    opts := []yourprovider.Option{yourprovider.WithAPIKey(key)}
    if p.BaseURL != "" {
        opts = append(opts, yourprovider.WithBaseURL(p.BaseURL))
    }
    adapters = append(adapters, yourprovider.New(opts...))
```

And `config/gateway.yaml`, as a commented-out example block alongside the others.

---

## 4. The conformance suite

[`internal/provider/conformance/`](../internal/provider/conformance/). You add
**one function** to `adapters_test.go` and **one test** that calls it. The
existing three are each about 40 lines.

```go
func yourSubject() conformance.Subject {
    return conformance.Subject{
        New:   func(baseURL string) provider.Adapter {
            return yourprovider.New(yourprovider.WithBaseURL(baseURL),
                                    yourprovider.WithAPIKey(testCredential))
        },
        Model: "your-concrete-model-id",

        SentSystemPrompt:    func(body map[string]any) bool { /* your wire format */ },
        SentSamplingParams:  func(body map[string]any) bool { /* did temperature arrive? */ },
        SentToolDeclaration: func(body map[string]any, name string) bool { /* your tool dialect */ },

        VendorVocabulary: []string{"your_stop_reason", "yourFieldName", "your_id_prefix"},
    }
}

func TestYourAdapterConformance(t *testing.T) { conformance.Run(t, yourSubject()) }
```

Then add your subject to the `subjects` map in
`TestEveryAdapterServesTheSameCanonicalRequest`.

### Why the Subject carries vendor-aware predicates

Most of the suite is vendor-blind: it drives the exported `Adapter` interface and
inspects only canonical values, which is what lets one body of assertions cover
every provider. But three checks — did the system prompt actually arrive, did the
sampling parameters actually arrive, did the tool schema actually arrive — are
only answerable by looking at the **upstream** request, whose field names are
vendor-specific by definition.

Teaching the suite three wire formats would put provider knowledge outside an
adapter. So you supply a predicate instead; it lives in your test file, which is
allowed to know your vendor's spellings. All three are **required** — the suite
`t.Fatal`s if you omit one, with the reason: *"an adapter that silently drops the
system prompt passes every other check in this suite."*

### What `Run` checks

Twelve subtests, each named for the promise it protects.

| Subtest | What it asserts |
|---|---|
| `declared_capabilities_are_honest` | Provider name matches `Name()`; valid `SystemPromptStyle`; streaming declared; non-zero context, output, and stop-sequence limits. |
| `unary_serves_the_canonical_request` | `object == "chat.completion"`; **`ID` is empty**; `Model` is the logical id; one choice, assistant role, expected content, `finish_reason: stop`; provider-reported token counts exactly; `total == prompt + completion`; **exactly one upstream request**; the system prompt arrived. |
| `streaming_serves_the_canonical_request` | Concatenated deltas equal the unary text; at least 3 events (a genuinely incremental translation of a multi-word answer cannot be shorter); terminal is `done`; the terminal usage matches; exactly one upstream request; the system prompt arrived. |
| `unary_tool_call` | `finish_reason: tool_calls`; `content` is **null**; one tool call with a non-empty id, type `function`, the right name; `arguments` parse as JSON with the expected value; the tool declaration reached the provider with its schema. |
| `streaming_tool_call` | Fragments reassemble; terminal `done` with `tool_calls`; first fragment carried an id or a name; arguments concatenate to valid JSON. |
| `tool_result_round_trip` | A **second turn** echoing the assistant's tool-call turn plus a `tool` result succeeds. This finds what single-turn tests cannot: an adapter that emits an id it cannot later resolve passes every single-turn test and breaks the second turn of every tool-using conversation. |
| `finish_reasons_land_in_the_closed_set` | Ten cases (five behaviors × unary and streaming). `ok → stop`, `max_tokens → length`, `refusal → content_filter`, `tool_call → tool_calls`, and an **unrecognized** vendor stop reason → *any* member of the closed set. A safety stop must terminate with `done`, not `error`. |
| `upstream_statuses_map_to_canonical_codes` | The status table above, on both paths; the `retryable` boolean; `rate_limited` carries a non-zero `retry_after`; `provider_context` is populated; the upstream body never appears in the caller-visible message. Plus a deadline case → `timeout`. |
| `truncated_stream_terminates_with_error` | An upstream that dies mid-generation terminates with `error`, never `done`, and content was delivered first. |
| `client_disconnect_cancels_upstream` | Two subtests: cancelling the context, and calling `Close()` on a **live** context. Both must make the mock observe the teardown. An adapter that relies only on `ctx` passes the first and leaks the generation in the second. |
| `declared_capabilities_are_kept` | For `sampling_params`, `seed`, `json_mode`, `json_schema`, and `vision`: a `true` declaration must serve the request (and, for sampling params, the value must have reached the provider), and a `false` declaration must return `capability_unsupported` whose message **names the capability**. |
| `no_vendor_string_reaches_canonical_form` | Serializes the unary response, every stream event, and four error envelopes, and searches each for `SharedVendorVocabulary` plus your own `VendorVocabulary`. Also asserts the concrete model id does not appear in the canonical response. |

`Drain` is the stream validator behind several of these. It asserts one `open`
first, exactly one terminal, nothing after the terminal, non-nil payloads on every
event, that `Err()` agrees with the terminal event, that the terminal event
carries the highest sequence number, and that every projected event serializes.

### The cross-adapter equivalence test

`TestEveryAdapterServesTheSameCanonicalRequest` runs the same fixture through
every adapter and asserts the canonical results are **equal**. This is the Phase-2
gate and it catches what no per-adapter run can: an adapter can pass its own
conformance while producing a subtly different canonical shape — a different
`object` string, a stringly-typed usage total, content wrapped differently — and
only a side-by-side comparison finds it. Equivalence, not individual correctness,
is what makes a provider swappable.

Which adapter is the comparison reference is arbitrary and must stay arbitrary:
if it mattered, the canonical model would be privileging a provider.

### `VendorVocabulary`

Add your provider's own stop-reason, error, and field spellings. Every entry is
checked against **all** adapters, not just yours — an adapter leaking a
competitor's vocabulary is at least as alarming as leaking its own.

The curation rule: a string belongs there if and only if it is a provider
spelling that is **not** also a legitimate canonical value. One provider's stop
reason really is the literal string `"stop"`, which is also the canonical finish
reason, so forbidding it would fail every correct adapter. Overlaps like that are
covered by the closed-set membership check instead.

### Running it

```bash
go test ./internal/provider/...            # your package plus conformance
go test -race -count=1 ./...               # what CI runs
make leak-check                            # streaming tests with leak detection
```

The race detector is not optional. The streaming pump is concurrent by
construction, and a suite that does not race-test does not exercise the risk the
project signed up for.

---

## 5. The traps

Each of these was hit by at least one of the three existing adapters.

### Capability declaration

**Declaring `sampling_params` because the parameter exists.** Anthropic declares
it **false** — current Claude models *reject* `temperature` and `top_p` rather
than ignoring them, so forwarding a caller's temperature turns a working request
into a hard 400. The capability exists precisely because this is a real case.
Test it against the live API before declaring it true.

**Declaring the union of what your provider family supports.** Capabilities are
per *model*, not per provider. Gemini's three models share a capability map but
differ 8× in `MaxOutputTokens` (65,536 vs 8,192); OpenAI's differ 2.6× in context
and 4× in output. Routing filters on these numbers.

**Forgetting `MaxStopSequences`.** It is not decoration — the negotiator cannot
tell a supported count from an unsupported one without it, and conformance fails a
zero. The three existing values are 4, 4, and 5.

**Advertising vision because the API accepts an image field.** Gemini rejects a
*URL* image source outright (`capability_unsupported`) because the safe fetcher
that would inline it is an open security item. Declaring `vision: true` is still
correct — the capability is about the modality, not the delivery mechanism — but
you must handle the delivery difference explicitly rather than passing a URL your
provider will not fetch.

### Error classification

**Surfacing the provider's 401 as the caller's 401.** All three map 401/403 to
`internal`. It is the *gateway's* credential that was rejected.

**Treating every 429 as retryable.** OpenAI's `insufficient_quota` arrives as a
429 and means the account is out of credit — no amount of backoff fixes it, so it
maps to `internal` and carries no retry-after. A body-level code is often the
only way to tell "slow down" from "you are out of money".

**Trusting `Retry-After` to be a number.** Both hand-rolled adapters parse it as
an integer of seconds and **fall back to 1000 ms** when it is absent or
unparseable — never to zero. A retryable error with no delay invites exactly the
retry storm the gateway exists to prevent, and conformance asserts a non-zero
`retry_after` on `rate_limited`. Note that neither adapter parses the HTTP-date
form of the header; if your provider uses it, you will need to.

**Letting the upstream body into the message.** Conformance greps for
`mockprovider.UpstreamDetail` in the caller-visible message on every error
behavior. Wrap the cause instead.

**Classifying a non-error as an error.** Gemini's pre-generation safety block is
HTTP **200** with no candidates. It is turned into `content_filtered` in
`TranslateResponse`, not in `ClassifyError`, because it never reaches the error
path. Look for your provider's equivalent.

### Streaming shape

**Buffering the upstream stream and replaying it.** Explicitly forbidden, and
conformance catches the crude version: fewer than 3 events for a multi-word
response fails.

**Treating `finish_reason` as terminal.** The OpenAI adapter deliberately does
not, because usage arrives in a *later* chunk with an empty `choices` array.
Terminating on the finish reason loses the token counts entirely. Its terminal
trigger is the `[DONE]` sentinel; on a clean EOF with a finish reason already
seen it finishes anyway, and on a clean EOF *without* one it errors.

**Assuming a terminal frame exists.** Gemini has no sentinel and no terminal
event — termination is decided at EOF from accumulated state. Handle both shapes.

**Assembling tool calls by id.** OpenAI correlates fragments by `index`, not by
id, and the id only appears on the first fragment. Gemini does not fragment at
all. Neither assumption is portable; key on the index the provider gives you.

**`Close()` that only closes the body.** Conformance has a dedicated subtest with
a live context: hold the `CancelFunc` and call it before closing.

**Emitting anything after the terminal event.** `Drain` fails immediately, and
the sequence-number check catches the subtler version.

### Token accounting

**Reporting an estimate as provider-reported.** Nothing may fall back to a local
count. If the provider did not report, the field is zero.

**Missing the usage opt-in.** OpenAI streams report no usage at all unless
`stream_options.include_usage` is set at translate time. Conformance's terminal
usage assertion is what catches this, and its failure message says so.

**Assuming `total_tokens` is populated.** Both hand-rolled adapters compute
`prompt + completion` when the upstream total is zero. Conformance asserts the
identity holds.

**Getting reasoning tokens backwards.** This is the sharpest one. OpenAI's
`completion_tokens` **already includes** reasoning tokens, so the adapter must
not add them. Gemini's `candidatesTokenCount` **excludes** `thoughtsTokenCount`,
so the adapter must add them:

```go
// gemini
CompletionTokens: u.CandidatesTokenCount + u.ThoughtsTokenCount,
```

Getting this wrong under-reports spend on every reasoning request and the error is
invisible until a reconciliation against the invoice. Both adapters record the
same known gap: `canonical.Usage` has no `reasoning_tokens` field, so the
breakdown is lost even though the total is right.

**Forgetting `CachedTokens`.** OpenAI reads
`prompt_tokens_details.cached_tokens`; Gemini reads `cachedContentTokenCount`;
Anthropic reads `CacheReadInputTokens`. All three spell it differently and all
three matter to cost attribution.

---

## 6. Checklist

Before you open the PR:

- [ ] `test/mockprovider/<yours>.go` handles every `Behavior`, embeds
      `UpstreamDetail` in error bodies, and counts requests and cancellations.
- [ ] The route is registered in `test/mockprovider/mock.go`.
- [ ] Every capability is declared explicitly, including the false ones, with a
      comment for each false one.
- [ ] `TranslateRequest` opens with `canonical.Missing` and names the missing
      capability in the error.
- [ ] `Response.ID` is empty; `Response.Model` is the logical id.
- [ ] Exactly one upstream call per `Complete` / `Stream`. No SDK retries.
- [ ] `Close()` cancels the context and then closes the body.
- [ ] Usage opt-in (if any) is set at translate time.
- [ ] Reasoning tokens are added or not added, deliberately, with a comment.
- [ ] 401/403 → `internal`. Upstream body never in the caller-visible message.
- [ ] A `Subject` is registered in `conformance/adapters_test.go`, including in
      `TestEveryAdapterServesTheSameCanonicalRequest`.
- [ ] `VendorVocabulary` lists your stop reasons, error codes, field names, and id
      prefixes.
- [ ] The provider is wired into `buildRegistry` in `cmd/gateway/main.go` and
      shown as a commented block in `config/gateway.yaml`.
- [ ] `make check` passes.

---

## Appendix: shared machinery you may not need yet

Two helpers in `internal/provider` are built, tested, and **not currently wired
into the running gateway** — the routing engine reimplements their logic in its
own funnel. They are worth knowing about so you do not duplicate them, and worth
not depending on:

- **`negotiate.go`** — `Negotiate` / `NegotiateRoute` decide serve / route /
  degrade / reject for a request against a target or an ordered candidate list,
  with a declared degradation ladder (`json_schema → json_object →
  prompt_instructed_json`) that only descends when policy permits.
- **`alias.go`** — `Aliases` maps a logical alias to an ordered candidate pool,
  validated against the registry at construction, and computes a pool's
  capabilities as the intersection of its candidates'.

Neither is called from `cmd/gateway` or `internal/gateway` today; the routing
package cites them in comments as the model its own walk mirrors.
