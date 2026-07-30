# Security Policy

## Reporting a vulnerability

**Do not open a public issue for a security vulnerability.**

Report it privately through [GitHub Security Advisories](https://github.com/PrasanBora/llm-inference-gateway/security/advisories/new),
which creates a channel visible only to maintainers.

Please include: what you found, how to reproduce it, and the impact you
believe it has. A proof of concept helps but is not required to file.

**Expected response:** acknowledgement within 3 business days, an initial
assessment within 7, and a fix or a stated mitigation timeline before public
disclosure. If a report turns out not to be a vulnerability, you will get a
reason rather than silence.

This project is pre-1.0 and not yet recommended for production use, so there
are no supported release branches to backport to. Fixes land on `main`.

## What is in scope

The gateway sits on the request path between application teams and model
providers, holds provider credentials on their behalf, and enforces the
tenant boundary. The categories that matter most:

| Area | Why it is sensitive | Design reference |
|---|---|---|
| **Credential exposure** | The gateway holds provider keys for every team. A leak into a log, trace, error body, or response is the highest-severity class of bug in this project. | [14-security §6](docs/14-security.md), [ADR-0009](docs/decisions/0009-centralized-provider-key-custody.md) |
| **Cross-tenant leakage** | One principal observing another's data — through the cache, shared counters, telemetry, or an error body — breaks the isolation the gateway exists to provide. | [14-security §5](docs/14-security.md) |
| **Authentication and authorization** | Anything that lets a caller act as a principal their key does not grant, or that lets key-probing distinguish "unknown" from "revoked". | [14-security §3–4](docs/14-security.md), [05 §3](docs/05-api-specification.md) |
| **SSRF via multimodal URLs** | A caller-supplied media URL is fetched by the gateway, which sits inside the network perimeter. | [14-security §9](docs/14-security.md) (threat T) |
| **Cost exhaustion** | Spend is an attack surface here, not just an operational concern — a request pattern that bypasses limits or budgets is a security issue. | [09-rate-limiter](docs/09-rate-limiter.md), [14-security §10](docs/14-security.md) |
| **Cache correctness** | A cache hit that returns another caller's answer, or a semantically-wrong answer served confidently, is a correctness *and* trust failure. | [07-cache-design](docs/07-cache-design.md), [ADR-0007](docs/decisions/0007-semantic-cache-correctness-threshold.md) |

## What is not a vulnerability

- **Unimplemented phases.** The [roadmap](docs/16-roadmap.md) is explicit about
  what does not exist yet. The rate limiter, budgets, and caching land in
  Phases 4 and 5; their absence today is scope, not a flaw. [TODO.md](TODO.md)
  tracks it.
- **The static key store.** `internal/auth`'s `StaticStore` is documented as
  unsuitable for production — it has no rotation and no revocation
  propagation. Production key custody is a Phase 0 cross-cutting item.
- **The local dev credential.** The bearer token in `config/gateway.yaml`
  (`glw_local_dev_key`) is published deliberately. It grants access to nothing
  but a gateway you are running yourself.
- **The mock provider.** `test/mockprovider` does not authenticate, by design.
  It exists to fail on demand.

## Credential handling invariants

These are enforced, not aspirational, and a report showing any of them broken
is treated as a vulnerability:

1. **A provider key is never placed on the request context.** The schema in
   [04 §3](docs/04-system-design.md) forbids it, so a key cannot be captured by
   a trace snapshot or a context dump. Adapters fetch credentials at call time
   and hold them in local scope only.
2. **An upstream error body is never propagated to a caller.** The canonical
   error keeps its cause in an unexported field reachable via `errors.Unwrap`
   for server-side logs, and that field is not serialized — a provider error
   that echoes a credential or prompt content cannot reach the client.
3. **A bad *gateway* credential surfaces as `internal`, never as the caller's
   `401`.** Mapping it to 401 would send an application team debugging their
   own key for a misconfiguration they cannot see.
4. **Credentials are referenced from config, never embedded in it.** Config is
   version-controlled and widely readable; only the environment-variable name
   lives there. CI rejects an inline `api_key`.
5. **Logs redact sensitive attribute names as a backstop.** This is defense in
   depth — rule 1 is the primary control.

`internal/obs` and `internal/ingress` carry tests asserting 2–5 against real
captured output, and CI greps the tree for committed key shapes.

## Coordinated disclosure

We will credit you in the advisory unless you ask otherwise. Please give us a
chance to ship a fix before publishing; if you have a disclosure deadline, say
so in your first message and we will work to it.
