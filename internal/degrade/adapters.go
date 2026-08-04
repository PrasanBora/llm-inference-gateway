package degrade

import "github.com/PrasanBora/llm-inference-gateway/internal/canonical"

// Per-subsystem adapters over Recorder.
//
// Each subsystem declares the narrow interface it needs — internal/cache wants
// "the store failed open" and nothing else about the ladder — and these satisfy
// those interfaces. The indirection buys two things.
//
// It breaks a cycle: this package's own tests exercise the cache, so a cache
// that imported degrade.Recorder concretely could not be tested from here.
//
// And it keeps each subsystem unable to mark a rung that is not its own. A
// shared Recorder handed to every package would let the cache mark the limiter's
// rung, which is not a mistake anyone makes deliberately and is very hard to
// find once made — the health surface would name a dependency that is fine.

// CacheRecorder adapts a Recorder to internal/cache's DegradeRecorder.
type CacheRecorder struct{ R *Recorder }

// CacheDegraded marks the exact-cache rung as taken (04 §9.1).
func (c CacheRecorder) CacheDegraded(detail string) (canonical.Degradation, bool) {
	if c.R == nil {
		return canonical.Degradation{}, false
	}
	return c.R.Take(DepCache, ClassNone, detail)
}

// CacheRecovered clears it.
func (c CacheRecorder) CacheRecovered() {
	if c.R != nil {
		c.R.Recovered(DepCache, ClassNone)
	}
}
