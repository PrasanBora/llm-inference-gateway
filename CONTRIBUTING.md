# Contributing

Thanks for looking. This document covers how the project is built, what a
change is judged against, and the one contribution surface that is
deliberately made cheap: **writing a provider adapter**.

Read [README §13 Development Philosophy](README.md#13-development-philosophy)
first. It is short, and every rule below follows from it.

## The two rules that matter most

**1. Design before code.** The expensive mistakes in infrastructure are
architectural, and architecture is cheapest to change on paper. If a change
alters a documented decision, fix [`docs/`](docs/) and the
[ADR log](docs/decisions/) **first**, then the code. A PR that quietly
contradicts a design doc will be asked to reconcile them, because the docs are
the project's memory and a stale doc is worse than no doc.

If you find a genuine design gap, that is a valuable contribution on its own —
open an issue describing it rather than working around it in code.

**2. Respect the phase boundaries.** [TODO.md](TODO.md) is sequenced by
dependency and risk, not by what is fun. Phases do not absorb the next one's
scope: you cannot do cost-aware routing before cost metering exists, and you
cannot fail over before there are two providers. A PR that implements a later
phase's feature early will be asked to split it, even if the code is good,
because the sequencing is what keeps each phase's gates meaningful.

The current state is tracked in TODO.md. `- [x]` is done; `- [ ]` is open.

## Getting set up

```bash
make build      # gateway + mock provider
make test       # suite under the race detector
make check      # everything CI runs: fmt, vet, lint, test
make run-mock & # deterministic upstream on :9090
make run        # gateway on :8080
```

You do **not** need a provider credential. Point the `anthropic` provider in
`config/gateway.yaml` at `base_url: http://localhost:9090` and the whole
system runs offline against the mock. See
[README § Running it locally](README.md#running-it-locally).

`make up` brings up the full dev environment via docker-compose.

## What CI enforces

- `gofmt`, `go vet`, and [golangci-lint](.golangci.yaml).
- `go mod tidy` produces no diff.
- **The race detector.** This is not optional.
  [ADR-0015](docs/decisions/0015-go-for-request-path.md) accepts goroutine
  leaks and races as the characteristic hazard of the chosen execution model,
  and the streaming pump is concurrent by construction. A suite that does not
  race-test does not exercise the risk we signed up for.
- **A credential scan.** CI greps the tree for committed key shapes and rejects
  an inline `api_key` in `config/`. If you need a realistic-looking credential
  in a test, make it *not* match a real key shape — see the note on
  `providerSecret` in `internal/ingress/server_test.go` for why.

## Writing a provider adapter — the cheap contribution

Per [16-roadmap §17](docs/16-roadmap.md), adapter-writing is the intentionally
low-friction way in. The interface is small
([`internal/provider/adapter.go`](internal/provider/adapter.go)), and
[`internal/provider/anthropic/`](internal/provider/anthropic/) is the worked
example to copy.

Your adapter owns six responsibilities
([06-provider-abstraction §4.1](docs/06-provider-abstraction.md)):

| Responsibility | Where it lives | The correctness stake |
|---|---|---|
| `DeclareCapabilities` | adapter method | Routing filters on this. Overstating support routes requests to a target that cannot serve them. |
| `TranslateRequest` | package function | Canonical → vendor wire format. Must not leak vendor concepts back. |
| `TranslateResponse` | package function | Vendor → canonical. Must not fabricate fields the vendor did not provide. |
| stream translation | `stream.go` | Must be genuinely incremental. Buffering the whole stream to fake it destroys time-to-first-token. |
| `ClassifyError` | package function | Maps every failure into the canonical taxonomy. Must not misclassify retryable vs terminal. |
| `ReportUsage` | package function | Token counts and billing basis. An estimate must never be presented as provider-reported. |

### The three rules an adapter must not break

**A vendor type never escapes the package.** If a reviewer finds a provider
name or a vendor field name anywhere outside an adapter, that is a defect
regardless of behavior — it is a future migration break
([06 §4.2](docs/06-provider-abstraction.md)).

**An adapter classifies; it does not decide.** `ClassifyError` turns a
`429 + Retry-After` into a canonical `rate_limited`. Whether to retry, fail
over, or trip the breaker is the shared reliability layer's decision, read off
your classification ([06 §4.3](docs/06-provider-abstraction.md)). Do not add
retry logic to an adapter — including by leaving a vendor SDK's built-in
retries enabled. The Anthropic adapter pins `WithMaxRetries(0)` for exactly
this reason, and the comment there explains what breaks otherwise.

**A declared capability is a promise.** If your provider *rejects* a parameter
rather than ignoring it, declare that capability `false` and let the gateway
return `capability_unsupported`. Silently dropping a caller's `temperature`
changes the answer they get without telling them
([05 §5.1](docs/05-api-specification.md)). `CapSamplingParams` exists because
this is a real case, not a hypothetical one.

### Testing your adapter

Extend `test/mockprovider` with your provider's wire format and failure modes,
then assert:

- Every provider stop reason lands inside the closed canonical
  `finish_reason` set — including an unrecognized one.
- Every upstream status maps to the right canonical code, and a bad *gateway*
  credential maps to `internal`, not the caller's `401`.
- A client disconnect cancels the upstream generation. Assert this at the
  **upstream boundary** — that the provider observed the teardown — not merely
  that the gateway returned. `TestClientDisconnectCancelsUpstreamGeneration`
  shows the pattern; anything weaker passes while the wasted-token leak ships.
- A truncated upstream stream terminates with `error`, never `done`.

## Pull requests

- One logical change per PR. If you cannot describe it in a sentence, split it.
- Say **why**, not just what. The diff shows what changed; the description
  should explain the reasoning a reviewer cannot reconstruct.
- Reference the design doc section or TODO item your change implements.
- Comments explain *why*, not *what* — match the density of the code around
  you. If a comment restates the line below it, delete it.
- `make check` passes before you open the PR.

## Reporting bugs

Include what you expected, what happened, and the `request_id` if the gateway
returned one — it is the join key across every log, span, and metric for that
request.

For anything security-related, **do not open a public issue.** See
[SECURITY.md](SECURITY.md).
