package semantic

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Shared fixtures. Every test in this package builds on these, so a change to the
// "safe by default" posture shows up here once rather than in thirty places.

const testClass = "faq"

// calibratedThreshold is a Threshold that Validate accepts. Tests need one because the
// SHIPPED default deliberately does not validate — it carries no CalibrationRef, so a
// deployment that adopts it unchanged gets permanent misses (FR-CACHE-010). A test
// that forgot this would silently assert "the tier misses" for the wrong reason.
func calibratedThreshold(emb Embedder) Threshold {
	id := ""
	if emb != nil {
		id = emb.Identity()
	}
	return Threshold{
		MinSimilarity:             DefaultMinSimilarity,
		FalsePositiveBudget:       DefaultFalsePositiveBudget,
		EmbeddingModel:            id,
		CalibrationRef:            "test-calibration",
		MeasuredFalsePositiveRate: 0,
		MeasuredNegatives:         70,
	}
}

// servingPolicy is the minimum configuration that actually serves: all three of
// ADR-0007's affirmative statements made.
func servingPolicy(emb Embedder) Policy {
	return Policy{
		Enabled:     true,
		SafeClasses: []string{testClass},
		Threshold:   calibratedThreshold(emb),
	}
}

func testPrincipal(team string) auth.Principal {
	return auth.Principal{Team: team, Product: "support", Environment: "prod", PolicyRef: "default"}
}

func userRequest(text string) *canonical.Request {
	zero := 0.0
	return &canonical.Request{
		Model:       canonical.Target{Logical: "chat-default"},
		Messages:    []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent(text)}},
		Temperature: &zero,
	}
}

func answer(text string) *canonical.Response {
	return &canonical.Response{
		Object:  "chat.completion",
		Model:   "chat-default",
		Choices: []canonical.Choice{{Index: 0, Message: canonical.ResponseMessage{Role: canonical.RoleAssistant, Content: &text}, FinishReason: canonical.FinishStop}},
		Usage: canonical.Usage{
			PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30,
			EstimatedCost: &canonical.Cost{Currency: "USD", Amount: "0.00042", IsEstimate: true},
		},
	}
}

// exactMiss is what the exact tier reports for an eligible request it did not have.
func exactMiss() cache.Result {
	return cache.Result{Outcome: canonical.CacheOutcome{Outcome: "miss"}}
}

// exactHit is what the exact tier reports when it answered. The semantic tier must not
// run at all in this case (07 §6.1).
func exactHit() cache.Result {
	kind := "exact"
	return cache.Result{Outcome: canonical.CacheOutcome{Outcome: "hit", Type: &kind}}
}

func lookupFor(team, text string) LookupRequest {
	return LookupRequest{
		Principal:   testPrincipal(team),
		Request:     userRequest(text),
		Exact:       exactMiss(),
		ExactPolicy: cache.DefaultPolicy(),
		Class:       testClass,
	}
}

// seed indexes one question/answer pair so a later lookup has a neighbour to find.
func seed(t *testing.T, c *Cache, team, question, response string) {
	t.Helper()
	res := c.Lookup(context.Background(), lookupFor(team, question))
	if res.Hit() {
		t.Fatalf("seed %q unexpectedly hit an empty index", question)
	}
	if res.Writeback == nil {
		t.Fatalf("seed %q produced no writeback (reason %q); nothing would be indexed", question, res.Reason)
	}
	c.Store(context.Background(), res.Writeback, answer(response), nil)
}

// ----------------------------------------------------------------------------
// Test doubles
// ----------------------------------------------------------------------------

// failingEmbedder always errors — the unreachable embedding service.
type failingEmbedder struct{ calls int }

func (f *failingEmbedder) Embed(context.Context, string) ([]float32, error) {
	f.calls++
	return nil, errors.New("embedding service unavailable")
}
func (f *failingEmbedder) Identity() string { return "failing" }
func (f *failingEmbedder) Dimensions() int  { return 8 }

// blockingEmbedder honors its deadline and nothing else — the slow service that must
// resolve as a miss when the budget expires (04 §2.5).
type blockingEmbedder struct{ delay time.Duration }

func (b blockingEmbedder) Embed(ctx context.Context, _ string) ([]float32, error) {
	select {
	case <-time.After(b.delay):
		return []float32{1, 0, 0, 0, 0, 0, 0, 0}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (b blockingEmbedder) Identity() string { return "blocking" }
func (b blockingEmbedder) Dimensions() int  { return 8 }

// malformedEmbedder returns a vector that cannot be compared.
type malformedEmbedder struct{ vec []float32 }

func (m malformedEmbedder) Embed(context.Context, string) ([]float32, error) {
	if len(m.vec) == 0 {
		return nil, ErrMalformedVector
	}
	return m.vec, nil
}
func (m malformedEmbedder) Identity() string { return "malformed" }
func (m malformedEmbedder) Dimensions() int  { return 8 }

// countingEmbedder wraps another and counts calls. The exact-hit ordering test uses it
// to prove no embedding happened, which is the only way to show the tier did not run
// rather than merely did not hit.
type countingEmbedder struct {
	inner Embedder
	calls int
}

func (c *countingEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	c.calls++
	return c.inner.Embed(ctx, text)
}
func (c *countingEmbedder) Identity() string { return c.inner.Identity() }
func (c *countingEmbedder) Dimensions() int  { return c.inner.Dimensions() }

// failingIndex always errors — the unreachable vector store.
type failingIndex struct{}

func (failingIndex) Search(context.Context, Partition, []float32, int, time.Time) ([]Candidate, error) {
	return nil, errors.New("index unavailable")
}
func (failingIndex) Upsert(context.Context, Partition, Record) error {
	return errors.New("index unavailable")
}
func (failingIndex) DeleteScope(context.Context, string) error {
	return errors.New("index unavailable")
}

// leakyIndex is a DELIBERATELY BROKEN index: it ignores the partition filter and
// returns whatever it holds, closest first.
//
// It exists to test the one defence that should be dead code forever — Cache.Lookup's
// re-assertion that a returned candidate belongs to the partition that was searched.
// A defence nobody has seen work is a defence nobody knows is wired up, and this is the
// only way to see it work without shipping the bug it guards against.
type leakyIndex struct{ inner *MemoryIndex }

func (l *leakyIndex) Search(ctx context.Context, part Partition, vector []float32, k int, now time.Time) ([]Candidate, error) {
	l.inner.mu.RLock()
	var all []storedPoint
	var owners []string
	for pid, bucket := range l.inner.points {
		for _, p := range bucket {
			all = append(all, p)
			owners = append(owners, pid)
		}
	}
	l.inner.mu.RUnlock()

	var out []Candidate
	for i, p := range all {
		if len(p.rec.Vector) != len(vector) {
			continue
		}
		out = append(out, Candidate{Record: p.rec, Partition: owners[i], Similarity: dot(vector, p.rec.Vector)})
	}
	// Closest first, across EVERY partition. This is the leak.
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j].Similarity > out[i].Similarity {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if k > 0 && len(out) > k {
		out = out[:k]
	}
	_ = part
	_ = now
	return out, nil
}

func (l *leakyIndex) Upsert(ctx context.Context, part Partition, rec Record) error {
	return l.inner.Upsert(ctx, part, rec)
}
func (l *leakyIndex) DeleteScope(ctx context.Context, scopeID string) error {
	return l.inner.DeleteScope(ctx, scopeID)
}
