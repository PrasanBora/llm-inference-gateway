# ADR-0004: Server-Sent Events as the default streaming transport

## Status

**Accepted** — Phase 0.

## Context

LLM responses are generated token by token, and callers want tokens as they are
produced rather than waiting for the full completion. The gateway must therefore
stream responses through its pipeline: the provider adapter receives a stream
from the upstream provider, the gateway relays canonical streaming deltas
([ADR-0001](0001-canonical-request-model.md)) to the client, while observability
and cost metering observe the stream.

We must choose the default client-facing streaming transport. The dominant
options — Server-Sent Events (SSE), WebSocket, and HTTP chunked/gRPC streaming —
differ in directionality, infrastructure compatibility, client-library support,
and operational complexity.

Relevant forces:

- The LLM inference interaction is overwhelmingly **half-duplex**: the client
  sends one request, then receives a stream of output tokens. There is no
  routine need to send more data to the model mid-generation.
- The gateway is HTTP-native at ingress (auth, routing, load balancing all
  assume HTTP). Whatever we pick must pass cleanly through ordinary HTTP
  infrastructure, proxies, and CDNs.
- The de-facto streaming convention among LLM providers is already SSE-style
  event streams over HTTP, so client ecosystems are built around it.

## Decision

The gateway uses **Server-Sent Events (SSE)** as the **default** streaming
transport for responses. A streaming request receives a `text/event-stream`
response carrying canonical streaming deltas as SSE events, terminated by a
defined end-of-stream event. Non-streaming requests continue to receive a single
buffered response.

SSE is the *default*, not the only conceivable transport. This ADR does not
preclude adding a WebSocket or bidirectional surface later for genuinely
duplex use cases; it commits to SSE as the baseline that every client can rely
on.

## Alternatives Considered

### Alternative A: WebSocket

Use a WebSocket connection for streaming, giving a persistent bidirectional
channel between client and gateway.

- **Pros:** Full duplex — the client can send data mid-stream, which enables
  future interactive scenarios (barge-in, live tool results, cancellation
  signaling in-band). Single long-lived connection can multiplex many requests.
- **Cons:** Heavier: a stateful, long-lived connection that cuts against the
  stateless request path ([ADR-0002](0002-stateless-request-path.md)) and
  complicates load balancing, scaling, and failover. Many HTTP proxies, CDNs,
  and corporate networks treat WebSocket upgrades poorly. Auth, backpressure, and
  reconnection semantics are all more complex. The bidirectionality is unused by
  the common inference interaction.
- **Why rejected:** We would pay WebSocket's operational and infrastructure cost
  for a duplex capability the primary use case does not need. SSE fits the
  half-duplex reality and the HTTP-native pipeline far better. WebSocket remains
  a candidate for a *later, opt-in* transport if truly bidirectional workloads
  emerge.

### Alternative B: HTTP chunked transfer / gRPC streaming

Stream raw chunked HTTP responses (a bare `Transfer-Encoding: chunked` body) or
adopt gRPC server-streaming.

- **Pros (chunked):** Maximally simple on the wire; no event framing overhead.
  **Pros (gRPC):** Strong typing, efficient binary framing, first-class streaming
  in the gRPC ecosystem, built-in flow control.
- **Cons (chunked):** No standard event framing or event-id/resume semantics —
  we'd reinvent SSE's framing badly, and clients would need bespoke parsing.
  **Cons (gRPC):** Requires HTTP/2 end-to-end and gRPC-aware infrastructure and
  clients; poor browser support without a proxy shim; a much heavier client
  integration story than "read an event stream". It fights the ubiquitous-HTTP
  compatibility goal.
- **Why rejected:** Raw chunked streaming means reinventing event framing; gRPC
  imposes an ecosystem and infrastructure tax that contradicts the "works
  everywhere over plain HTTP" goal. SSE gives standardized framing over ordinary
  HTTP with broad existing client support.

## Consequences

**Positive:**

- SSE rides on ordinary HTTP/1.1+ and passes through standard proxies, load
  balancers, and CDNs with minimal fuss. No connection-upgrade negotiation.
- It matches the half-duplex shape of inference and the SSE-style conventions
  clients already expect from LLM providers, minimizing integration effort.
- It is compatible with the stateless request path: an SSE response is just a
  long-lived HTTP response from a stateless handler, not a stateful session.
- Framing (event boundaries, event ids, comments/keep-alives) is standardized, so
  clients use off-the-shelf SSE parsers.

**Negative / accepted costs:**

- **No mid-stream failover.** This is the significant limitation. Once the
  gateway has begun relaying tokens to the client and the upstream provider fails
  partway through generation, we cannot transparently re-issue the request to a
  different provider and splice a fresh token stream onto the partial one already
  delivered — the client has already received a prefix that a retried generation
  would not continue coherently. Failover ([ADR-0008](0008-routing-as-configuration.md))
  is therefore only fully transparent *before the first token is emitted*; after
  that, a mid-stream upstream failure surfaces to the client as a truncated
  stream plus an error event. This is an inherent property of streaming, not
  specific to SSE, but SSE does not rescue us from it.
- SSE is effectively unidirectional. In-band client-to-gateway signaling
  mid-stream (e.g. cancellation) must use a side channel (e.g. closing the
  connection, or a separate request), not the stream itself.
- Long-lived streaming responses tie up a connection and a handler for the
  duration of generation, which must be accounted for in connection limits,
  timeouts, and keep-alive handling.

## Links

- Related ADRs: [ADR-0001](0001-canonical-request-model.md) (canonical streaming
  deltas are what SSE carries); [ADR-0002](0002-stateless-request-path.md) (SSE
  keeps streaming compatible with a stateless path);
  [ADR-0008](0008-routing-as-configuration.md) (failover scope is bounded by the
  mid-stream limitation described here).
- Design docs: [10-streaming](../10-streaming.md).
- [README](../../README.md) — streaming as a first-class concern.
