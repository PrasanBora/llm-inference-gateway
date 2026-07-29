# ADR-0000: &lt;Short, decision-oriented title&gt;

> Copy this file to `NNNN-kebab-case-title.md`, fill in every section, and add a
> row to the [index](README.md). Delete this quote block and the inline guidance
> notes before marking the ADR Accepted.

## Status

One of: **Proposed** / **Accepted** / **Deprecated** / **Superseded by
[ADR-XXXX](XXXX-title.md)**.

Include the date the status last changed. Accepted ADRs are immutable — a change
of direction is a *new* ADR, not an edit to this one.

## Context

The forces at play and the problem being solved. What constraint, tension, or
requirement makes a decision necessary here? State the invariants and goals this
decision must respect (e.g. the canonical form is the spine; the request path is
stateless). Be concrete about the tradeoff axis — latency vs. consistency,
fidelity vs. stability, correctness vs. hit-rate — because that axis is what the
Alternatives section trades along.

Write this section so that a reader who disagrees with the decision still agrees
with the framing of the problem.

## Decision

The single choice we are committing to, stated plainly and in the active voice
("We use…", "The gateway holds…"). One decision per ADR. If you find yourself
writing "and also", consider splitting into two ADRs.

## Alternatives Considered

Each real alternative gets its own subsection. An alternative with only cons was
never a real alternative — if it had no pros, no one would have proposed it, and
the reader learns nothing from seeing it dismissed. Present each honestly.

### Alternative A: &lt;name&gt;

- **Pros:** …
- **Cons:** …
- **Why rejected:** the specific force from Context that makes this the wrong
  call *for us*, not a generic dismissal.

### Alternative B: &lt;name&gt;

- **Pros:** …
- **Cons:** …
- **Why rejected:** …

## Consequences

What becomes true now that we've decided. **Both directions are mandatory.**

- **Positive:** what gets easier, safer, faster, or cheaper.
- **Negative / accepted costs:** the debt we take on, the capability we forgo,
  the failure mode we now own, the assumption we are betting on. This is the
  most valuable part of the ADR — it is what a future engineer needs when the
  cost comes due.

State any assumption whose failure would invalidate the decision, and how we'd
know it failed.

## Links

- Related ADRs: [ADR-XXXX](XXXX-title.md) — relationship.
- Design docs: [NN-name](../NN-name.md).
- [README](../../README.md) — relevant section.
