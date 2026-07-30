package watch

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
)

// TestNoReaderIsDisturbedByASwap is the load-bearing test for 04 §6.2 and the
// Phase 7 exit criterion that a config change ships "with no request errors during
// reload".
//
// It runs concurrent readers against the snapshot while the reloader swaps in a
// loop, and asserts three things the pointer swap is supposed to guarantee:
//
//  1. A reader never observes a nil or half-applied snapshot. Every version N in
//     this test carries N models and a description that encodes N, so a torn read
//     is detectable rather than merely improbable — a reader that saw version N
//     with N-1 models would fail, and that is the shape a mutate-in-place refresh
//     would produce.
//  2. A reader's own view never goes backwards. Version monotonicity is a property
//     of what a reader can observe, not just of what the reloader accepts.
//  3. A single read is internally consistent: whatever a request captured at
//     ingress, it can keep reading for its whole life. That is modelled here by
//     holding one *config.Config across many field reads while swaps continue.
//
// Under -race, it additionally proves there is no data race between the swap and
// the readers, which is the mechanical reason a reload cannot error a request.
func TestNoReaderIsDisturbedByASwap(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: versionedConfig(1)}
	r, _, _ := newTestReloader(t, src, "", clock)

	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	const (
		readers  = 8
		versions = 300
	)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan string, readers*4)

	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var lastSeen int64
			for {
				select {
				case <-stop:
					return
				default:
				}

				// (1) and (2): a coherent snapshot whose version never regresses
				// for this reader.
				cfg := snap.Load()
				if cfg == nil {
					errs <- "reader observed a nil snapshot"
					return
				}
				if cfg.Version < lastSeen {
					errs <- "reader observed a version regression"
					return
				}
				lastSeen = cfg.Version
				if int64(len(cfg.Models)) != cfg.Version {
					errs <- "reader observed a torn snapshot: model count does not match its version"
					return
				}
				if got := cfg.Models["m1"].Description; got != descFor(cfg.Version) {
					errs <- "reader observed a torn snapshot: description does not match its version"
					return
				}

				// (3): the in-flight-request guarantee. One captured pointer stays
				// coherent across many reads while swaps continue underneath.
				held := snap.Load()
				heldVersion := held.Version
				for range 32 {
					if held.Version != heldVersion ||
						int64(len(held.Models)) != heldVersion ||
						held.Models["m1"].Description != descFor(heldVersion) {
						errs <- "a captured snapshot changed under an in-flight reader"
						return
					}
				}
			}
		}()
	}

	// Swap as fast as the reloader will go, so the readers above are contending
	// with a real swap rather than an occasional one.
	for v := int64(2); v <= versions; v++ {
		src.set(versionedConfig(v), nil)
		if out := r.Reload(context.Background()); out != OutcomeApplied {
			close(stop)
			wg.Wait()
			t.Fatalf("version %d: Reload = %q, want %q", v, out, OutcomeApplied)
		}
	}

	close(stop)
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}

	if got := snap.Load().Version; got != versions {
		t.Errorf("final version=%d, want %d", got, versions)
	}
	if s := r.Stats(); s.Applied != versions {
		t.Errorf("Applied=%d, want %d", s.Applied, versions)
	}
}

// TestConcurrentReloadAndReadThroughRun repeats the assertion through the real
// poll loop rather than direct Reload calls, so the ticker, the fetch timeout, and
// cancellation are all in the path.
func TestConcurrentReloadAndReadThroughRun(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: versionedConfig(1)}
	r, health, _ := newTestReloader(t, src, "", clock)

	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		r.Run(ctx)
	}()

	var wg sync.WaitGroup
	stop := make(chan struct{})
	bad := make(chan string, 8)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				cfg := snap.Load()
				if cfg == nil || int64(len(cfg.Models)) != cfg.Version {
					bad <- "incoherent snapshot observed during a live reload loop"
					return
				}
				// The readiness surface is scraped concurrently with reloads, and it
				// must not be the thing that races.
				_ = health.Report().Checks()
			}
		}()
	}

	for v := int64(2); v <= 40; v++ {
		src.set(versionedConfig(v), nil)
		time.Sleep(time.Millisecond)
	}

	deadline := time.Now().Add(3 * time.Second)
	for snap.Load().Version < 40 {
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}

	close(stop)
	wg.Wait()
	cancel()
	<-runDone

	close(bad)
	for msg := range bad {
		t.Error(msg)
	}
	if got := snap.Load().Version; got == 1 {
		t.Error("the poll loop applied nothing")
	}
}

// versionedConfig builds a config whose SHAPE encodes its version: version N has N
// logical models, and m1's description names N. That makes a torn read a test
// failure rather than something a reader would have to be unlucky to notice.
func versionedConfig(version int64) config.Config {
	cfg := config.Defaults()
	cfg.Version = version
	cfg.Providers["p1"] = config.Provider{Type: "anthropic", BaseURL: "http://127.0.0.1:1"}
	for i := int64(1); i <= version; i++ {
		desc := ""
		if i == 1 {
			desc = descFor(version)
		}
		cfg.Models["m"+strconv.FormatInt(i, 10)] = config.Model{
			Description: desc,
			Candidates:  []config.Candidate{{Provider: "p1", Model: "model-a"}},
		}
	}
	return cfg
}

func descFor(version int64) string { return "version-" + strconv.FormatInt(version, 10) }
