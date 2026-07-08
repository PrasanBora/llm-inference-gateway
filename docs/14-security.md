# 14 — Security

> **Status:** Design phase. This document defines the security posture, trust boundaries, and threat model of the LLM Inference Gateway. It is a design document, not a certification, an audit, or a compliance attestation. Where it makes a claim, that claim is a design commitment the implementation must honor and a later review must verify; where it declines to make one, that silence is deliberate and stated.
>
> **Audience:** Engineers building and operating the gateway, security reviewers evaluating whether it is safe to place on the path of the organization's most sensitive data, and platform leads deciding what the gateway will and will not be accountable for. This document assumes familiarity with [01-problem-statement](01-problem-statement.md) and [03-high-level-architecture](03-high-level-architecture.md); it repeatedly refers back to the specific failures named there.

---

## Table of Contents

1. [Purpose & Security Posture](#1-purpose--security-posture)
2. [Trust Boundaries](#2-trust-boundaries)
3. [Authentication](#3-authentication)
4. [Authorization](#4-authorization)
5. [Multi-Tenancy & Isolation](#5-multi-tenancy--isolation)
6. [Secret Management](#6-secret-management)
7. [Data Governance & Privacy](#7-data-governance--privacy)
8. [Provider-Side Security](#8-provider-side-security)
9. [Threat Model](#9-threat-model)
10. [Prompt-Injection & Content Safety](#10-prompt-injection--content-safety)
11. [Auditability](#11-auditability)
12. [Compliance Considerations](#12-compliance-considerations)
13. [Design Tradeoffs & Alternatives](#13-design-tradeoffs--alternatives)

---

## 1. Purpose & Security Posture

The security case for this gateway is a genuine duality, and the honest way to open this document is to state both halves at full strength rather than lead with the flattering one.

**The gateway is a security improvement.** Before it exists, provider API keys — high-value secrets that grant unbounded spend authority against a third party — are sprawled across every service that calls a model. This is the failure named in [01 §4.4](01-problem-statement.md#44-authentication-and-secrets): keys copied into config files, leaked into logs, rotated inconsistently so that a rotation misses a service and breaks it, and, worst, a compromised key that cannot be *confidently* revoked because nobody knows every place it lives. The gateway collapses that sprawl into one custodian. It also makes policy uniform: one place to enforce which teams may call which providers, one place to redact, one place to enforce residency, one place that sees every request and can therefore attribute, audit, and rate-limit it. Diffuse, unaccountable security becomes centralized, accountable security. That is a real and large win.

**The gateway is also a concentrated risk, and the same properties produce both.** The thing that makes centralized key custody a win — one place that holds every provider key — also makes the gateway the single most valuable target in the organization's infrastructure. It holds the crown jewels *and* sits on the path of the organization's most sensitive data: prompts and completions routinely contain PII, credentials, proprietary source code, unreleased strategy, and regulated records (see [01 §2](01-problem-statement.md#2-the-shape-of-the-problem)). A compromised gateway is not one leaked key and not one leaked conversation; it is potentially *all* keys and a tap on *all* inference traffic. The blast radius of the win and the blast radius of the failure are the same radius.

This document does not resolve the duality by pretending the risk away. It resolves it the only honest way: by treating the concentration as a design constraint, not a footnote. The gateway earns the right to be a chokepoint by being **harder to compromise than the N sprawled integrations it replaces, and better instrumented to detect and contain compromise if it happens.** Concretely, the posture is:

- **Least privilege everywhere.** No principal — client, tenant, operator, or gateway instance itself — holds more authority than its function requires. The gateway holds provider keys but exposes *capabilities*, never the keys.
- **Isolation is the first-class invariant.** In a multi-tenant system on shared data, the single non-negotiable property is that no tenant's data, budget, or cache result ever reaches another tenant. Section 5 treats this as the strongest requirement in the document.
- **Fail toward safety, deliberately.** Where a security control cannot make a decision — auth backend unreachable, policy store unavailable — the design states, per control, whether it fails open or closed, and why. Silence here is how chokepoints become breaches.
- **Assume breach; instrument for it.** The gateway is a target. Detection, audit, and blast-radius containment are designed in, not bolted on, because "prevent compromise" is a goal you cannot fully achieve and "detect and contain compromise" is one you can.
- **Sensitive data is a liability by default.** Prompts and completions are the most sensitive bytes the gateway touches. The default is to *not* retain them; logging their content is opt-in and governed (Section 7, [13-observability](13-observability.md)).

Everything below is an elaboration of these five commitments against specific boundaries and threats.

---

## 2. Trust Boundaries

Security reasoning is boundary reasoning: you cannot protect what you have not drawn a line around. The gateway sits at the intersection of three boundaries, each with a different trust assumption and a different thing crossing it.

```
                          TRUST BOUNDARY DIAGRAM
                          (data-plane, one request)

  ┌───────────────────────────────────────────────────────────────────────┐
  │  ORG-INTERNAL NETWORK (semi-trusted)                                    │
  │                                                                         │
  │   ┌───────────────┐                                                     │
  │   │  Application  │   Boundary A: client ↔ gateway  (INTERNAL)          │
  │   │  (tenant:     │   crosses: client API key (or mTLS identity),       │
  │   │   team/prod/  │            prompt content, request metadata         │
  │   │   env)        │   assumes: caller is inside the org perimeter but   │
  │   └──────┬────────┘            NOT implicitly trusted — authN + authZ   │
  │          │ TLS                 on every request; no ambient authority   │
  │          ▼                                                              │
  │   ╔═══════════════════════════════════════════════════════════╗        │
  │   ║                      GATEWAY (the chokepoint)              ║        │
  │   ║   Ingress→RateLimiter→Normalize→Cache→Routing→Adapters     ║        │
  │   ║                                                            ║        │
  │   ║   Holds: provider keys (via secrets system), tenant        ║        │
  │   ║          policy, and — transiently — prompt/response bytes  ║        │
  │   ╚══╤═══════════════╤═══════════════════════════════╤═════════╝        │
  │      │ Boundary C    │ Boundary C                    │                  │
  │      │ (STATE)       │ (STATE)                        │                  │
  │      ▼               ▼                                │                  │
  │  ┌────────┐   ┌──────────────┐  ┌───────────┐         │                  │
  │  │ Secrets│   │ Cache        │  │ Config /  │         │                  │
  │  │ system │   │ (exact+      │  │ policy    │         │                  │
  │  │ (keys) │   │  semantic)   │  │ store     │         │                  │
  │  └────────┘   └──────────────┘  └───────────┘         │                  │
  │                                  ┌───────────┐         │                  │
  │                                  │ Telemetry │◄────────┘                  │
  │                                  │ / logs    │  Boundary C (STATE)        │
  │                                  └───────────┘                            │
  └──────────────────────────────────────┬──────────────────────────────────┘
                                          │  Boundary B: gateway ↔ provider
                                          │  (EXTERNAL — leaves the org)
                                          │  crosses: prompt content + the
                                          │  provider key, over outbound TLS
                                          ▼
                             ┌───────────────────────────┐
                             │  THIRD-PARTY LLM PROVIDER  │  (untrusted:
                             │  (data recipient)          │   a data
                             └───────────────────────────┘   RECIPIENT)
```

### Boundary A — Application ↔ Gateway (internal)

**What crosses:** a client credential (API key or mTLS identity) resolving to a principal, plus the request payload including prompt content and routing metadata.

**Trust assumption:** the caller is *inside the organizational perimeter but not implicitly trusted*. There is no ambient authority: being on the internal network is necessary but never sufficient. Every request is authenticated (Section 3) and authorized (Section 4). This is a deliberate rejection of the "soft interior" network model — a compromised internal service must not be able to impersonate a tenant or borrow spend authority merely by being inside the firewall. TLS is required even for intra-org hops; the internal network is treated as observable.

### Boundary B — Gateway ↔ Provider (external)

**What crosses:** prompt/response content *and* a provider API key, leaving the organization for a third party. This is the boundary where the organization's most sensitive data exits its own control.

**Trust assumption:** the provider is **untrusted, and specifically is a *data recipient*.** This framing matters. The provider is not merely a service that could fail; it is a party that *receives* the organization's data and may retain, log, or train on it per its own terms. The gateway cannot make the provider trustworthy — contracts and DPAs do that, and they are an org-level concern. What the gateway *can* do, and must, is enforce *which* providers are permitted to receive *which* data (Sections 7 and 8), validate what comes back (Section 8), and constrain egress so the gateway talks only to known provider endpoints.

### Boundary C — Gateway ↔ Its State Stores (internal, high-value)

**What crosses:** four distinct flows to four stores, each with a different sensitivity:

| Store | What crosses | Sensitivity | Non-negotiable |
|---|---|---|---|
| Secrets system | Provider keys, read on demand | Crown jewels | Keys never leave this boundary except toward a provider; never to logs, cache, or telemetry |
| Cache (exact + semantic) | Prompt/response bytes, keyed | High (holds content) | Key is tenant-scoped; encrypted at rest; a hit must never cross tenants (Section 5, [07-cache-design](07-cache-design.md)) |
| Config / policy store | Tenant→principal→authz rules | High (defines authority) | Integrity is paramount — a tampered policy is a privilege escalation |
| Telemetry / logs | Metrics, and *optionally* content | Mixed | Content logging is opt-in and governed; keys and secrets are never emitted ([13-observability](13-observability.md)) |

**Trust assumption:** these stores are inside the gateway's own trust domain but are treated as *separately compromisable*. A leak of the cache is a content leak; a leak of the config store is a policy-integrity failure; a leak of the secrets store is the worst case. They are isolated from each other so that compromising one does not hand over the others (Section 9, "compromised gateway instance").

The single most important sentence about these boundaries: **the gateway expands the trust boundary for the organization's most sensitive data** (a concern also raised in [01 §6.3](01-problem-statement.md#63-just-buy-a-vendor-gateway-product) against vendor products). Prompts that previously flowed app→provider now flow app→gateway→provider, and the gateway persists nothing of them by default but *sees* all of them. That expansion is the price of centralization, and it is justified only if the gateway is more defensible than the sprawl it replaces. The rest of this document is the argument that it is.

---

## 3. Authentication

Authentication answers one question: *which principal is making this request?* Everything downstream — authorization, rate-limit counters, cost attribution, audit — depends on getting a truthful, attributable answer on every request. An unauthenticated or mis-attributed request is not merely a security hole; it is a request whose cost lands on the wrong budget and whose audit trail names the wrong actor.

### 3.1 The principal model

A client credential resolves to a **principal**, and a principal is not a person — it is a `(tenant, product, environment)` tuple:

- **Tenant** — the isolation unit (a team, a business unit, or a customer in a customer-facing deployment). Tenant is the boundary Section 5 forbids anything from crossing.
- **Product** — the specific application or feature within a tenant, for cost attribution and finer policy.
- **Environment** — `prod` / `staging` / `dev`, because a staging key must never carry prod authority or prod budget, and vice versa.

Resolution is `credential → principal` and happens at Ingress, first, before any other pipeline stage runs. The resolved principal is then carried through the entire pipeline as the authoritative identity for rate limiting ([09-rate-limiter](09-rate-limiter.md)), routing/authz (Section 4), and cost metering ([15-cost-tracking](15-cost-tracking.md)). See [05-api-specification](05-api-specification.md) for the wire format of the credential.

### 3.2 API keys: issuance, rotation, revocation, scoping

The primary client credential is a gateway-issued API key. Two properties are mandatory, and both are direct answers to the [01 §4.4](01-problem-statement.md#44-authentication-and-secrets) sprawl problem:

**Keys must be *attributable*.** Every key maps to exactly one principal. This is the difference between the pre-gateway world — where a single provider key is shared by many services and a 429 or a spend spike cannot be traced to a culprit (Scenario B in [01 §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)) — and the gateway world, where every request carries a principal and every dollar and every error has a name. Shared, unattributable keys are prohibited by construction: issuing one key per principal is the mechanism that makes attribution possible.

**Keys must be *revocable*.** A key is a liability that must be extinguishable *immediately and confidently*. The pre-gateway failure was precisely the inability to revoke: a leaked provider key could not be killed because no one knew every service holding it, so revocation meant an outage of unknown scope. The gateway inverts this. Because client keys are gateway-issued and gateway-checked on every request, revoking one is a single authoritative action with a known, single-principal blast radius. **Confident revocation is a headline feature of the security model, not a maintenance detail.**

| Lifecycle operation | Mechanism | Design commitment |
|---|---|---|
| **Issuance** | Admin/self-service mints a key bound to one principal, with scopes attached | Key material is high-entropy; only a hash is stored, never the plaintext (the gateway cannot show a key twice) |
| **Rotation** | Overlapping validity: new key issued and active while old key still valid, then old key retired | Zero-downtime — no window where a rotating client is broken; encourages frequent rotation by making it cheap |
| **Revocation** | Immediate invalidation; propagates to all gateway instances fast enough to matter | Single-principal blast radius; effective within a bounded, small interval, not "eventually" |
| **Scoping** | Key carries the authorization scopes of its principal (Section 4) | A leaked key grants only its principal's least-privilege scope, never org-wide authority |

Keys are **secrets**, and the gateway treats its own client keys with the same discipline it demands for provider keys: never logged (Section 6, Section 9 "injection into logs"), transmitted only over TLS, stored only as hashes.

### 3.3 Service identity (mTLS) option

API keys are bearer tokens: possession is authority, which makes them simple but leak-prone. For service-to-service callers inside the org, the gateway supports **mutual TLS / workload identity** as a stronger alternative or complement. Here the calling workload presents a certificate tied to its service identity (from the org's existing identity/mesh infrastructure), and the gateway resolves *that* identity to a principal. The advantages over bearer keys:

- **Non-bearer.** A stolen cert without its private key is useless; there is no secret string to paste into a log or a config file by accident.
- **Short-lived by default.** Workload certs rotate on the order of hours, shrinking the exploitation window relative to a long-lived key.
- **Ties into existing service identity**, so the gateway does not become a parallel identity system for services that already have one.

The two are not exclusive: a common pattern is mTLS to establish the *channel* and workload identity, with an API key (or scoped token) still carrying the fine-grained principal for products that multiplex over one service identity. The gateway treats both as inputs to the same `credential → principal` resolution. The tradeoff — mTLS is stronger but requires the caller to participate in a PKI, which not every internal client can — is why keys remain the baseline and mTLS the upgrade.

---

## 4. Authorization

Authentication establishes *who*; authorization establishes *what they may do*. A principal that is authenticated is not thereby permitted everything — least privilege means a principal holds exactly the authority its function requires and no more. Authorization in the gateway is per-tenant and covers four distinct dimensions.

### 4.1 What a principal may do

| Dimension | Question it answers | Enforced against |
|---|---|---|
| **Model / provider access** | Which logical models and which providers may this principal invoke? | Routing input and provider adapters ([06-provider-abstraction](06-provider-abstraction.md)) |
| **Routing overrides** | May this principal pin a provider, force a model, or disable cache — or only accept gateway defaults? | Routing stage; override requests from unauthorized principals are rejected, not silently honored |
| **Budget scope** | What spend ceiling and rate does this principal have, and against which budget does its usage count? | Rate limiter and cost meter ([09-rate-limiter](09-rate-limiter.md), [15-cost-tracking](15-cost-tracking.md)) |
| **Data-residency scope** | Which regions/jurisdictions may this principal's data be routed to, i.e. which providers may *receive* it? | Routing residency filter (Section 7, [08-routing](08-routing-engine.md)) |

The routing-override dimension deserves emphasis: routing overrides are *privileged*. Allowing an arbitrary tenant to force a specific provider or disable the cache is both a cost lever and a residency bypass, so the ability to override defaults is itself an authorization grant, not a free-for-all request parameter. Most principals get sensible defaults and no override rights; a small set of privileged principals may override within their scope.

### 4.2 Policy model

Authorization is expressed as **declarative, per-tenant policy** held in the config/policy store (Boundary C), evaluated on every request against the resolved principal. Design properties:

- **Deny by default.** A principal may invoke only what its policy explicitly grants. A newly minted key with an empty policy can do nothing. This is the opposite of the pre-gateway world, where any service holding the shared provider key could call anything the provider offered.
- **Least privilege, expressed narrowly.** Grants name specific logical models, specific residency regions, specific budgets — not wildcards, unless a wildcard is deliberately and visibly chosen.
- **Policy is data, not code, and its integrity is load-bearing.** Because a tampered policy is a privilege escalation (a residency bypass, a budget escape, a cross-tenant grant), changes to policy are themselves security-relevant events that are audited (Section 11), and the policy store's integrity is protected accordingly.
- **Evaluation is on the request path but cheap.** Authorization is a lookup against the resolved principal, not a network round-trip per request; policy is cached in-process and invalidated on change, consistent with the latency-vs-capability tension in [01 §11](01-problem-statement.md#11-constraints-and-forces).

Authorization decisions and, critically, policy *changes* are audited. See [04-system-design](04-system-design.md) for where the policy-decision point sits in the pipeline and [decisions/](decisions/) for the record of the deny-by-default choice.

---

## 5. Multi-Tenancy & Isolation

This is the strongest requirement in the document. State it without hedging:

> **No tenant's data, budget, or computed result may ever reach another tenant. Cross-tenant leakage is a critical failure, categorically worse than downtime.** An outage is recoverable and bounded; a cross-tenant data leak is unrecoverable, unbounded, and, in a customer-facing deployment, potentially existential.

Multi-tenancy creates two distinct isolation problems, and the gateway must solve both. They are usually discussed separately but they share the same root — shared infrastructure serving many tenants — so this section treats them together.

**Noisy-neighbor (availability isolation):** one tenant's traffic must not degrade another's. This is the Scenario B failure ([01 §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)) — a batch job exhausting a shared quota and taking down someone else's chatbot. It is solved by per-tenant rate-limit counters and budgets so that one tenant's consumption cannot draw down another's capacity ([09-rate-limiter](09-rate-limiter.md)).

**Data isolation (confidentiality):** one tenant's *content* must never appear in another tenant's response, logs, errors, or cache result. This is the more dangerous of the two, because it fails silently.

The tenant identifier from the resolved principal (Section 3) is the isolation key, and it must be woven through every stateful and observable component:

| Component | Isolation requirement | Failure if omitted |
|---|---|---|
| **Semantic + exact cache** ([07-cache-design](07-cache-design.md)) | **Tenant is part of the cache key.** A lookup for tenant A can only ever match an entry written by tenant A. | A cache hit crosses tenants — tenant A receives a completion generated for tenant B's prompt. The single worst bug this system can have. |
| **Rate-limit counters** ([09-rate-limiter](09-rate-limiter.md)) | Counters are per-tenant (and per-principal); no shared bucket across tenants. | Noisy neighbor (Scenario B); also a side channel — B could infer A's traffic from shared-counter behavior. |
| **Logs & telemetry** ([13-observability](13-observability.md)) | Every record is tenant-tagged; queries are tenant-scoped; content (if logged at all) is partitioned by tenant. | Tenant A's operator or dashboard sees tenant B's prompts. |
| **Error messages** | Errors reveal nothing about other tenants — no other tenant's identifiers, cache contents, or existence. | Errors become a cross-tenant information channel (e.g. a "cache collision" message leaking that B's data exists). |

The cache is the highest-risk surface and deserves the sharpest rule: **a cache hit must never cross a tenant boundary, and this is enforced by making the tenant a mandatory, non-optional component of the cache key — not a filter applied after lookup.** The distinction matters. A post-lookup filter can be forgotten in one code path; a tenant-scoped key structurally cannot return another tenant's entry because the other tenant's entries live at different keys. The semantic cache raises the stakes further: because it matches on *embedding similarity* rather than exact bytes, a cross-tenant semantic cache would leak on merely *similar* prompts, not just identical ones. The tenant partition must therefore be applied to the semantic index itself, so that similarity search never ranges across tenants. [07-cache-design](07-cache-design.md) owns this mechanism; this document owns the invariant.

Error-message discipline is the subtle one and is easy to under-weight. Errors are a classic information-leak channel: a message that says "your request collided with an existing cache entry" confirms another tenant's data exists; a stack trace can leak internal identifiers. The rule is that errors returned across Boundary A are scrubbed to the requesting tenant's own context and carry no cross-tenant signal, timing, or identifier.

---

## 6. Secret Management

Provider API keys are the crown jewels. They grant unbounded spend authority against a third party and, if leaked, produce both a financial loss and a data-exfiltration channel (an attacker with a provider key can send the org's data to the provider under the org's account). The entire pre-gateway secret-sprawl failure ([01 §4.4](01-problem-statement.md#44-authentication-and-secrets)) is what this section exists to solve.

### 6.1 Central custody, in a dedicated system

Provider keys live in a **dedicated secrets management system** (a purpose-built secrets store / KMS-backed vault), never in application config, environment variables baked into images, source control, or — ever — logs. The gateway *reads* keys from the secrets system at the moment of use and holds them only transiently in memory for the outbound provider call. Consequences of this design:

- **Applications never see provider keys at all.** The entire point of centralization: a tenant sends a request and the gateway attaches the appropriate provider key on the way out (Boundary B). The key never crosses Boundary A. This eliminates the sprawl at the source — there is nowhere for the key to be copied *to*, because no application ever holds it.
- **The gateway exposes capabilities, not keys.** A principal is authorized to *invoke a model*, not to *possess the key* that reaches it.

### 6.2 Rotation without downtime

Rotation must be routine and boring, because a rotation that risks an outage is a rotation that gets deferred, and deferred rotation is how the pre-gateway world ended up unable to rotate at all. The design supports **overlapping keys per provider account**: a new provider key is added and used for new requests while the old key remains valid, then the old key is retired once no in-flight request depends on it. Rotation is a config change in the secrets system, not a redeploy of every service. This directly reverses the [01 §4.4](01-problem-statement.md#44-authentication-and-secrets) failure where "a rotation misses a service and breaks it."

### 6.3 Scoping and blast-radius containment

A single compromised provider key should compromise as little as possible. The design contains blast radius by:

- **Scoping keys per provider and per account.** The gateway holds distinct keys per provider, and where a provider supports sub-account or project-scoped keys, per-workload keys, so that one leaked key exposes one provider account, not the org's entire provider footprint.
- **Isolating the secrets store from other state.** A compromise of the cache or telemetry store does not yield provider keys, because keys live in a separate system with its own access control (Boundary C). This is why Section 2 insists the state stores be separately compromisable.
- **Least-privilege access to the secrets system itself.** Only the gateway's provider-call path can read a given provider key; operators, dashboards, and other pipeline stages cannot.

### 6.4 Confident revocation

The counterpart to the pre-gateway inability to revoke: because provider keys live in one custodian and are used from one place, a compromised provider key can be revoked at the provider and replaced in the secrets system in one action, with a known blast radius (the requests routed through that key) and no archaeology to find every holder. **Confident, fast provider-key revocation is the concrete resolution of the [01 §4.4](01-problem-statement.md#44-authentication-and-secrets) problem** — the property the sprawled world could not offer at any price.

### 6.5 Keys are never logged

An absolute rule, stated separately because it is violated so often by accident: **no secret — provider key or client key — is ever written to logs, telemetry, error messages, traces, or cache.** This is enforced structurally (secrets are typed/wrapped so they do not serialize into log output) rather than by reviewer vigilance, because the "injection into logs" threat (Section 9) is a leak path that reviewer vigilance alone reliably misses. See [13-observability](13-observability.md) for the redaction guarantees on the telemetry path.

---

## 7. Data Governance & Privacy

Prompts and completions are, as [01 §2](01-problem-statement.md#2-the-shape-of-the-problem) establishes, frequently the organization's most sensitive data: PII, secrets, credentials, proprietary source code, unreleased plans, regulated records. The gateway sees all of it. This section defines what the gateway does — and pointedly does *not* do — with that data.

The governing default: **the gateway retains prompt and completion *content* by nothing more than the minimum needed to serve the request, and persists it beyond the request only when a governed policy explicitly opts in.** Metadata (token counts, latency, model, cost, cache outcome, principal) is retained for observability and cost; *content* is not, unless opted in.

### 7.1 The policies

| Control | Design commitment |
|---|---|
| **Content logging is OPT-IN and governed** | Prompt/response content is not logged by default. Enabling content logging for a tenant is an explicit, audited policy decision with a stated retention limit — never an ambient default. ([13-observability](13-observability.md)) |
| **Redaction / PII detection (optional)** | The gateway offers optional redaction/PII-detection hooks applied before content is logged or (where configured) before it is sent to a provider. Offered as a governed capability, not claimed as a guarantee — detection is best-effort and the application remains responsible for what it sends. |
| **Retention limits & deletion** | Any retained content (cache entries, opt-in content logs) has a bounded TTL and a deletion path. Cache entries expire ([07-cache-design](07-cache-design.md)); content logs have enforced retention windows; a deletion request can purge a tenant's retained content. |
| **Encryption in transit** | TLS on every hop — Boundary A (app↔gateway), Boundary B (gateway↔provider, outbound TLS), and Boundary C (gateway↔state stores). The internal network is treated as observable; nothing sensitive crosses it in cleartext. |
| **Encryption at rest** | Everything that persists content — the cache and any opt-in content logs — is encrypted at rest. A stolen disk or a compromised backup does not yield plaintext prompts. |
| **Data-residency enforcement** | Routing will not send a tenant's content to a provider/region outside that tenant's residency scope (Section 4). Residency is enforced *before* the outbound call, at the routing stage. ([08-routing](08-routing-engine.md)) |

### 7.2 The expanded-trust-boundary concern

The uncomfortable truth, stated plainly: **the gateway does not shrink the set of parties that see the org's sensitive data; centralization changes *custody*, not *exposure to providers*.** A prompt still ultimately flows to a third-party provider across Boundary B — that is the job. What the gateway adds is a *control point* on that flow: it can redact before egress, it can refuse to route to a non-compliant provider, it can encrypt everything it stores, and it can log (or refuse to log) the content under one governed policy instead of N ungoverned ones. The gateway improves *governance* of the exposure; it does not eliminate the exposure, and it would be dishonest to imply otherwise. The provider remains a data recipient (Section 8), and the org's contractual controls over that provider (DPAs, no-training terms) remain an org-level responsibility the gateway enforces the *routing* of but does not itself negotiate.

---

## 8. Provider-Side Security

Boundary B is where data leaves the organization, so it gets its own controls distinct from the client-facing ones.

- **Outbound TLS, verified.** Every provider call uses TLS with proper certificate verification. The gateway does not disable verification for convenience; a provider endpoint whose certificate does not validate is treated as an integrity failure, not a warning.
- **Validate provider responses.** The provider is untrusted (Boundary B), so its responses are validated before they are trusted downstream — parsed defensively, checked against the expected schema of the adapter ([06-provider-abstraction](06-provider-abstraction.md)), and never, for example, reflected into a log or an eval context in a way that would let a malicious or compromised provider response inject content into the gateway's own control plane. A response is data, not code.
- **Egress controls.** The gateway is permitted to make outbound connections only to the known set of provider endpoints. This is the primary mitigation for the SSRF threat (Section 9): if the gateway can only reach an allowlist of provider hosts, a maliciously crafted request cannot coerce it into reaching an arbitrary internal or external address. Egress allowlisting turns "the gateway makes outbound calls" from an open capability into a constrained one.
- **The provider is a data recipient, and residency/authz decide which provider gets which data.** The gateway cannot make a provider trustworthy — that is what DPAs and contracts are for, at the org level. What the gateway *enforces* is the mapping: this tenant's data, given its residency and authorization scope, may go to *these* providers and not those. The contractual layer decides *whether* a provider is acceptable; the gateway enforces *that only acceptable providers receive the data*. The division of responsibility is deliberate and should not be blurred: the gateway is an enforcement point for org-level data-handling decisions, not the maker of those decisions.

---

## 9. Threat Model

Threats are stated as **vector → impact → mitigation**. The list is not exhaustive of all conceivable attacks; it is the set of threats specific to *this* system's shape — a multi-tenant chokepoint holding all provider keys and seeing all inference data. Cost itself is an attack surface here, which is unusual and easy to miss.

| # | Threat | Vector | Impact | Mitigation |
|---|---|---|---|---|
| T1 | **Stolen client API key** | Key leaks from a caller's config/log/repo | Attacker impersonates one principal: spends its budget, sees responses to prompts it sends | Attribution to one principal + immediate confident revocation (§3.2); least-privilege scope caps blast radius; per-principal budget caps spend; anomaly detection on the principal's usage; mTLS option removes the bearer-token risk entirely (§3.3) |
| T2 | **Stolen provider key** | Key leaks from the gateway or secrets store | Attacker sends the org's data to the provider on the org's account; unbounded spend; data-exfil channel | Keys never leave the secrets system except toward the provider and never to logs (§6.1, §6.5); per-account scoping caps blast radius (§6.3); fast provider-side revocation + rotation (§6.4); secrets store isolated from other state so a cache/log breach does not yield keys |
| T3 | **Cross-tenant cache leak / cache poisoning** | Missing tenant scope in cache key; or a tenant writes an entry another tenant reads | Tenant A receives content generated for tenant B — critical confidentiality failure; or poisoned entries serve attacker-chosen responses | Tenant is a mandatory component of the cache key, applied to the semantic index itself, not a post-lookup filter (§5, [07-cache-design](07-cache-design.md)); cache entries authenticated/validated; freshness rules keep un-cacheable requests out of cache |
| T4 | **Prompt / log exfiltration** | Compromise of cache, telemetry, or opt-in content logs | The org's most sensitive data (PII, secrets, source) leaks in bulk | Content not retained by default (§7); opt-in only, with bounded retention + deletion; encryption at rest; content logs tenant-partitioned and access-controlled; redaction option before content is stored |
| T5 | **DoS / cost-exhaustion attack** | Attacker (external or a compromised internal principal) floods the gateway or drives expensive model calls to run up the bill | Availability loss *and* direct financial loss — **cost is the attack surface** ([01 §7](01-problem-statement.md#7-the-cost-dimension)) | Token-aware per-tenant rate limits and hard budget ceilings ([09-rate-limiter](09-rate-limiter.md)); a runaway or malicious principal hits its own ceiling without drawing down others (§5 noisy-neighbor); spend anomaly alerts; per-principal isolation makes one attacker's cost land on one budget |
| T6 | **SSRF via multimodal URL inputs** | A request includes a URL (image/document) the gateway or provider is asked to fetch; attacker points it at an internal address or metadata endpoint | Gateway coerced into reaching internal services / cloud metadata; internal data exfil | Egress allowlist restricts outbound to known provider endpoints (§8); URL inputs validated/constrained; fetching of user-supplied URLs, where supported, is sandboxed and denied access to internal ranges and metadata endpoints |
| T7 | **Injection into logs / telemetry** | Attacker embeds control characters, forged fields, or secrets-shaped strings in a prompt to corrupt or poison the log stream | Log forgery, breaking audit integrity; or coaxing a secret into a log line | Structured logging with encoded fields (no raw interpolation); secrets typed so they cannot serialize into logs (§6.5); content sanitized on the logging path; audit log integrity protected separately (§11) |
| T8 | **Compromised gateway instance** | An attacker gains code execution on a gateway node | Worst case: access to in-flight prompts, in-memory keys, and the ability to alter routing | Assume-breach posture: least-privilege instance identity; secrets fetched just-in-time and held transiently, not bulk-loaded; state stores separately access-controlled (a compromised instance is not automatically a compromised secrets store); egress allowlist limits exfil paths; audit + anomaly detection to detect and bound the compromise; blast-radius containment so one node is not all keys |
| T9 | **Insider access to prompts** | An operator or admin with legitimate access reads tenants' prompt content | Confidentiality breach by a trusted actor; hardest class to prevent | Default no-content-retention removes the standing pool of readable data (§7); access to any opt-in content logs is least-privilege, tenant-scoped, and itself audited (§11); separation of the prompt-content path from the operational-metrics path so routine operations never require content access |

Two threats deserve a note because they are unintuitive. **T5 (cost-exhaustion)** is the threat most gateways under-model: in a system that spends real money per request, denial-of-*wallet* is as real as denial-of-service, and the rate limiter is a *security* control, not only a reliability one — which is why [09-rate-limiter](09-rate-limiter.md) is load-bearing here. **T9 (insider access)** is the one the gateway can mitigate but not eliminate; the honest mitigation is to minimize the standing pool of sensitive data (no content by default) so that even a trusted insider has little to read, and to audit the access that does occur.

---

## 10. Prompt-Injection & Content Safety

Scope discipline matters here, and the honest answer is a boundary, not a feature.

**The gateway is not a prompt-firewall product, and this document does not claim it defends against prompt injection or jailbreaks.** Prompt injection — a malicious instruction embedded in user content that subverts the model's behavior — is fundamentally an *application-and-model-level* concern: it depends on the application's prompt construction, its use of tools, and the trust it places in model output. The gateway transports and governs inference (per the [README non-goals](../README.md#4-non-goals) and [01 §9](01-problem-statement.md#9-framing-the-problem-as-a-layer)); it does not become the application, and prompt-injection defense lives with the party that owns the prompt and acts on the completion. Claiming otherwise would be security theater — a false assurance that teams would build on.

What the gateway *does* offer, modestly and explicitly:

- **Content-filter passthrough / normalization.** Where a provider exposes content-safety controls or moderation signals, the normalization layer ([06-provider-abstraction](06-provider-abstraction.md)) surfaces them consistently across providers rather than flattening them away, so an application gets uniform access to whatever safety controls the underlying provider offers.
- **Optional hooks.** The gateway provides optional points (e.g. the redaction/PII hook from §7, or a policy hook) where an organization *may* insert its own content inspection. These are enabling surfaces, not a built-in firewall — the org supplies the policy; the gateway supplies the place to run it.

The line to hold: the gateway makes it *possible and consistent* to apply content controls, and it will not silently swallow the provider's safety signals — but the responsibility for prompt-injection and content-safety outcomes remains with the application. Stating this clearly is itself a security contribution, because the most dangerous outcome would be teams assuming a protection the gateway does not provide.

---

## 11. Auditability

If the gateway is a chokepoint, it must also be a *witness*. Audit logging is what turns "assume breach" from a slogan into an operational capability: it is how a compromise is detected, scoped, and reconstructed.

**What is audited** — the security-relevant control plane, distinct from request telemetry:

- **Key use** — issuance, rotation, revocation, and authentication outcomes (which principal authenticated, and failed-auth attempts).
- **Policy changes** — every change to authorization, budget, residency, or content-logging policy, with who changed it and when. A policy change is a change in who-may-do-what and is therefore inherently security-relevant (§4.2).
- **Admin actions** — operator access to any content, secrets-system access grants, and configuration changes.

**Tamper considerations.** An audit log an attacker can edit is worse than none, because it manufactures false confidence. The audit trail is therefore append-only and integrity-protected, written to a store separate from the operational data plane and with access controls distinct from those of the components it audits — so that compromising a gateway node (T8) does not grant the ability to erase the record of the compromise.

**Separation from prompt-content logging — a deliberate split.** Audit logging and content logging are different systems with different rules, and conflating them is a design error:

| | Audit log | Prompt-content log |
|---|---|---|
| Records | Control-plane events (who did what) | Prompt/response *content* |
| Default | Always on | **Off** (opt-in, §7) |
| Retention | Long, for forensics/compliance | Short, bounded TTL |
| Sensitivity | Metadata about actions | The org's most sensitive data |
| Access | Security/compliance, tightly scoped | Even more tightly scoped, tenant-partitioned, itself audited |

The separation means the always-on audit trail contains *no* prompt content — you can audit *that* a principal made a request and *what policy decision applied* without the audit log itself becoming a sensitive-data liability (T4). The two are complementary: audit answers "who acted and under what authority," content logs (when on) answer "what was said," and keeping them apart lets the first be comprehensive precisely because it is not sensitive.

---

## 12. Compliance Considerations

This document supports compliance; it does not claim certification. No statement here asserts SOC 2, ISO 27001, HIPAA, or any specific attestation — those are organizational programs, not properties of an architecture. What the architecture *does* provide is the mechanisms compliance programs require, so that achieving them is a matter of process and audit rather than re-engineering.

| Compliance need | How the architecture supports it | Section |
|---|---|---|
| **Data residency** | Residency scope is a per-tenant authorization dimension; routing enforces it before egress — data provably does not leave permitted regions/providers | §4, §7, [08-routing](08-routing-engine.md) |
| **Retention limits** | Content is not retained by default; what is retained (cache, opt-in logs) has enforced, bounded TTLs | §7 |
| **Right to deletion** | Retained content is tenant-partitioned with a deletion path; a per-tenant purge can be executed against cache and content logs | §5, §7 |
| **Data-processing transparency** | The audit trail records which providers received which tenants' data under which policy, enabling a defensible answer to "where did this data go?" | §11 |
| **Access accountability** | Every access to content and every policy change is attributable and audited | §11 |

The centralization argument returns here as a compliance argument: it is far easier to demonstrate compliant data handling for *one* governed chokepoint than for N sprawled integrations each handling data by its own undocumented conventions. The gateway does not make the organization compliant, but it makes compliance *demonstrable*, which in the sprawled world it structurally was not.

---

## 13. Design Tradeoffs & Alternatives

Security is a set of tradeoffs, and a design document that pretends otherwise is hiding its costs. The significant tensions, with the position taken and what it gives up. The reasoning behind each is recorded in [decisions/](decisions/).

### 13.1 Logging prompts for debugging vs. privacy

**Tension:** engineers debugging a bad completion or a routing bug badly want to see the actual prompt and response. Retaining that content makes debugging vastly easier — and creates the largest sensitive-data liability the system has (T4).
**Position:** **content logging is opt-in and governed** (§7). Default off, bounded retention, tenant-scoped, audited.
**What we give up:** debuggability by default. An engineer investigating an incident may not have the prompt content on hand and must either reproduce it or have the tenant opt in. We accept slower debugging in exchange for not maintaining a standing pool of the org's most sensitive data. This is the right trade for infrastructure that sees *everyone's* data, even though it is the less convenient one.

### 13.2 Fail-open vs. fail-closed on authentication

**Tension:** when the auth or policy backend is unreachable, the gateway must choose. **Fail-open** (allow the request) preserves availability but means an outage of the auth system becomes an authorization *bypass* — unauthenticated or unauthorized traffic flows, budgets are unenforced, residency is unchecked. **Fail-closed** (reject the request) preserves security but means an auth-system blip becomes a gateway outage, and the gateway is on the revenue-critical path ([01 §11](01-problem-statement.md#11-constraints-and-forces)).
**Position:** **fail closed on authentication and authorization.** A request whose principal or policy cannot be established is rejected. The gateway holds every provider key and sees every prompt; allowing unauthenticated traffic through it is a categorically worse outcome than a bounded availability hit. This is mitigated by making the authz path resilient (in-process policy cache, §4.2) so the backend being *momentarily* unreachable does not immediately fail requests — but when the decision genuinely cannot be made, it is made as *deny*.
**What we give up:** some availability, specifically a hard dependency of request-serving on the identity/policy plane being healthy. We accept it because the alternative converts a security control into a control that is absent exactly when the security infrastructure is stressed — the worst possible time.
**Nuance:** this is auth. Not every control fails closed — e.g. an *optional* redaction hook or a telemetry sink failing should not necessarily drop the request. Fail-open vs. fail-closed is decided per control, and the rule is: controls that gate *authority* fail closed; controls that are *enhancements* may fail open, degrading the feature, not the security boundary.

### 13.3 Centralized keys: concentrated risk vs. concentrated benefit

**Tension:** the whole thesis. Centralizing every provider key in one custodian is simultaneously the security win (§1, §6) and the concentrated risk (§1, T2, T8). The alternative — leave keys sprawled — distributes the risk but reintroduces every [01 §4.4](01-problem-statement.md#44-authentication-and-secrets) failure.
**Position:** **centralize, and earn it.** Concentration is accepted deliberately, on the condition that the gateway is *more defensible* than the sprawl it replaces (harder to compromise, blast-radius-contained via per-account scoping, isolated state stores) and *better instrumented* to detect and bound a compromise (audit, anomaly detection, assume-breach). A concentrated target that is hardened and watched is a better security posture than a diffuse attack surface that is neither — but only if the hardening and watching are real, which is why they are design commitments here and not aspirations.
**What we give up:** the comfortable illusion of distributed risk. We are explicit that we have built a high-value target, and we spend the rest of the document justifying that we can defend it. If we cannot, the honest conclusion is that the gateway should not be built — the duality is real, and this document refuses to resolve it by wishful thinking.

---

*Next: [15-cost-tracking](15-cost-tracking.md) develops the cost-attribution and budget-enforcement design that §5 (noisy-neighbor) and threat T5 (cost-exhaustion) depend on; [13-observability](13-observability.md) specifies the telemetry and content-logging guarantees §7 and §11 rely on. Decisions referenced here — content-logging opt-in, fail-closed auth, centralized-key acceptance — are recorded in [decisions/](decisions/). Return to the [README](../README.md) for how security fits the whole.*
