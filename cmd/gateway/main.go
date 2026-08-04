// Command gateway runs the LLM inference gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/config/watch"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/gemini"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/internal/routing"
	"github.com/PrasanBora/llm-inference-gateway/internal/shed"

	"github.com/redis/go-redis/v9"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "config/gateway.yaml", "path to the configuration file")
	// Reload cadence and the LKG path are FLAGS, not config fields, on purpose:
	// a hot-reloadable `interval: 100h` would disable the very mechanism that
	// would fix it, and an LKG path read from the config it protects is
	// circular.
	reloadInterval := flag.Duration("reload-interval", 15*time.Second,
		"how often to re-read the configuration source")
	lkgPath := flag.String("lkg-path", "",
		"path to persist the last-known-good configuration (empty disables persistence)")
	flag.Parse()

	rootCtx := context.Background()

	// The degradation ladder (04 §9) is constructed before anything that can
	// degrade, so every subsystem reports into one health view.
	health := degrade.NewHealth(degrade.NewLadder(), nil)

	bootLog := obs.NewLogger("info")
	// The reloader is constructed before the subsystems it will later push
	// policy into, so the hook is installed through a holder rather than
	// captured directly. Ordering it the other way would mean priming the
	// config after building things from it, which is impossible.
	var applyPolicy atomic.Pointer[policyApplier]

	reloader, err := watch.New(watch.NewFileSource(*configPath), watch.Options{
		Settings: watch.Settings{Interval: *reloadInterval, LKGPath: *lkgPath},
		Health:   health,
		Log:      bootLog,
		OnApply: func(c *config.Config) error {
			if fn := applyPolicy.Load(); fn != nil {
				return (*fn)(c)
			}
			return nil
		},
	})
	if err != nil {
		return err
	}

	// Prime before any reader. Per ADR-0017 the preference order is
	// source -> persisted last-known-good -> neither, and only the third case
	// leaves us with no snapshot at all.
	snap, err := reloader.Prime(rootCtx)
	if err != nil {
		// Rung 3: no config, and no proof we ever had one.
		//
		// ADR-0017 chooses to START and stay UNREADY rather than exit. Exiting
		// crash-loops: the orchestrator restarts the process, it fails again,
		// and the backoff grows — so the instance is furthest from recovery at
		// the moment the config store comes back. An unready instance recovers
		// by itself the second it can, and readiness gating is already what
		// keeps traffic off it in the meantime.
		//
		// Serving genuinely requires a snapshot, so this waits for one instead
		// of proceeding without. The health surface is up throughout, reporting
		// unready with the reason, which is the difference between an instance
		// an operator can diagnose and one that is simply gone.
		bootLog.Error("no configuration at startup and no last-known-good; "+
			"starting UNREADY and retrying rather than exiting (ADR-0017)",
			"error", err.Error(), "retry_interval", reloadInterval.String())

		snap, err = awaitConfig(rootCtx, reloader, *reloadInterval, bootLog)
		if err != nil {
			// The only way out of the wait is a shutdown signal. Reaching here
			// means the operator stopped us, not that we gave up.
			return err
		}
		bootLog.Info("configuration became available; continuing startup")
	}
	cfg := *snap.Load()
	log := obs.NewLogger(cfg.Telemetry.LogLevel)

	registry, err := buildRegistry(cfg)
	if err != nil {
		return err
	}

	authn := auth.NewAuthenticator(auth.NewStaticStore(buildKeyRecords(cfg)))

	// Telemetry starts before the listener so the first request is instrumented.
	// An error here is a CONFIGURATION fault only — a dead or unreachable
	// collector never fails this call, because 04 §2.9 forbids telemetry from
	// being a hard dependency of the request path.
	tel, err := obs.Start(rootCtx, obs.Config{
		Enabled:          cfg.Telemetry.Enabled,
		ServiceName:      "llm-inference-gateway",
		ServiceVersion:   ingress.Version,
		Environment:      cfg.Telemetry.Environment,
		Endpoint:         cfg.Telemetry.OTLPEndpoint,
		Insecure:         cfg.Telemetry.OTLPInsecure,
		TraceSampleRatio: cfg.Telemetry.TraceSampleRatio,
		MetricInterval:   cfg.Telemetry.MetricInterval,
		ExportTimeout:    cfg.Telemetry.ExportTimeout,
		BatchTimeout:     cfg.Telemetry.BatchTimeout,
		MaxQueueSize:     cfg.Telemetry.MaxQueueSize,
		CardinalityLimit: cfg.Telemetry.CardinalityLimit,
	}, log)
	if err != nil {
		return fmt.Errorf("start telemetry: %w", err)
	}

	cch, err := buildCache(cfg, health)
	if err != nil {
		return err
	}

	sem, err := buildSemanticCache(cfg)
	if err != nil {
		return err
	}

	lim, err := buildLimiter(cfg)
	if err != nil {
		return err
	}

	// The reliability executor owns retry, circuit breaking, and the failover
	// walk. Adapters classify failures; this layer decides what to do about
	// them, uniformly across providers (06 §4.3).
	// Overload control. Off unless configured, because a shedder that engages
	// on a mis-tuned threshold refuses traffic the process could have served —
	// the failure mode of the thing that exists to prevent failure.
	var shedder *shed.Shedder
	if cfg.Shed.TargetDelay > 0 || cfg.Shed.MaxInFlight > 0 {
		shedder, err = shed.New(cfg.Shed)
		if err != nil {
			return fmt.Errorf("shed policy: %w", err)
		}
		log.Info("overload shedding enabled",
			"target_delay", cfg.Shed.TargetDelay.String(),
			"max_in_flight", cfg.Shed.MaxInFlight)
	}

	meter, err := buildMeter(cfg, log)
	if err != nil {
		return err
	}
	if meter != nil {
		// Flushing on shutdown is what makes the last few seconds of spend
		// survive a deploy. Without it a rolling restart silently drops every
		// record still sitting in the emitter's buffer — a small, constant,
		// invisible undercount that only ever shows up as invoice drift.
		defer func() {
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(rootCtx), 5*time.Second)
			defer cancel()
			if err := meter.Close(flushCtx); err != nil {
				log.Warn("cost meter did not flush cleanly", "error", err)
			}
		}()
	}

	breaker := reliability.NewBreaker(cfg.Reliability.Breaker)
	exec := reliability.NewExecutor(cfg.Reliability, breaker)

	// The router reads the SAME breaker the executor writes, which is the point:
	// a target the reliability layer has tripped is a target routing must stop
	// planning for, and two independent health views would disagree exactly when
	// it mattered. It reads State rather than Allow — the router is a reader of
	// health, never a consumer of a half-open probe permit (08 §3.3).
	router, routeSigs, err := buildRouter(cfg, registry, breaker, lim)
	if err != nil {
		return err
	}

	// Now that the subsystems exist, teach reload how to reach them.
	//
	// Only what has a live-swap API is applied here, and the honest list is
	// short: the limiter's compiled policy and the router's compiled routing
	// document. Providers, cache stores, the meter, and telemetry are
	// constructed with connections and goroutines, and swapping those under a
	// running fleet is a different and much larger problem than swapping a
	// policy value — ADR-0014 scopes reload to POLICY for exactly that reason.
	// The startup log says which is which so an operator is not left to infer
	// it from a reload that appeared to succeed.
	applier := policyApplier(func(c *config.Config) error {
		var errs []error

		if lim != nil {
			if err := lim.SetPolicy(c.Limiter); err != nil {
				errs = append(errs, fmt.Errorf("limiter policy: %w", err))
			}
		}

		if router != nil && (len(c.Routing.LogicalModels) > 0 || len(c.Routing.Bundles) > 0) {
			// Compiled BEFORE the swap, so a routing document that no longer
			// compiles against the live registry leaves the previous one in
			// force. 08 §4.3's reject-wholesale rule: the router keeps serving
			// last-known-good rather than partially applying a broken edit.
			compiled, err := routing.Compile(c.Routing, routing.CompileOptions{
				Version: c.Version,
				Caps:    registry,
				Pools:   poolsFrom(*c),
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("routing policy: %w", err))
			} else {
				router.Store(compiled)
			}
		}

		return errors.Join(errs...)
	})
	applyPolicy.Store(&applier)

	// draining gates readiness during graceful shutdown. A draining instance
	// must fail readiness so the load balancer stops sending it new work, while
	// staying live long enough to finish in-flight streams (04 §9, Phase 7).
	var draining atomic.Bool
	srv := ingress.New(ingress.Deps{
		Snapshot:  snap,
		Registry:  registry,
		Auth:      authn,
		Log:       log,
		Telemetry: tel,
		Cache:     cch,
		Semantic:  sem,
		Router:    router,
		Meter:     meter,
		Shedder:   shedder,
		Limiter:   lim,
		Health:    health,
		Executor:  exec,
		Ready:     func() bool { return !draining.Load() },
	})

	// TLS is rendered BEFORE the listener binds, so a missing certificate is a
	// startup failure rather than a handshake failure the first client
	// discovers.
	tlsConfig, err := cfg.Server.TLS.TLSConfig()
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:      cfg.Server.Addr,
		Handler:   srv.Handler(),
		TLSConfig: tlsConfig,

		// No WriteTimeout: it would cap a legitimate long-running stream at a
		// fixed wall-clock bound regardless of activity. Stream liveness is
		// enforced by the three purpose-built stream timeouts instead
		// (10 §9), which can tell a stalled provider from a slow-but-healthy
		// generation. ReadHeaderTimeout still guards slowloris.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Watch for configuration changes. Cancelling ctx ends the loop, so no
	// separate stop call is needed.
	go reloader.Run(ctx)

	// The router's blended health score is refreshed OUT OF BAND (08 §5): the
	// walk over the breaker's snapshot happens here on a timer, and the request
	// path pays one atomic pointer load. Without this loop every score would sit
	// at 100 forever — the availability-weighted strategy would still route, but
	// it would be ranking on a constant.
	//
	// The open/closed STATE the eligibility filter reads is not affected: that
	// comes straight from the breaker on every call, because a circuit state one
	// refresh interval old is describing a different outage.
	if router != nil {
		routeSigs.run(ctx, cfg.Routing.Freshness.Health)
	}

	errCh := make(chan error, 1)
	go func() {
		// The transport mode is logged explicitly, including when it is
		// plaintext. A gateway that carries every prompt and every credential
		// in the organization should never leave "is this encrypted?" to be
		// inferred from the absence of a log line (14 §7).
		transport := "plaintext"
		switch {
		case tlsConfig != nil && cfg.Server.TLS.ClientCAFile != "":
			transport = "tls+mtls"
		case tlsConfig != nil:
			transport = "tls"
		}

		log.Info("gateway listening",
			"addr", cfg.Server.Addr,
			"transport", transport,
			"version", ingress.Version,
			"policy_version", cfg.Version,
			"providers", len(cfg.Providers),
			"logical_models", len(cfg.Models),
		)

		// ListenAndServeTLS takes empty paths because the certificate is
		// already loaded into TLSConfig above — passing them again would read
		// the files a second time and could pick up a DIFFERENT certificate
		// than the one validated at startup.
		var serveErr error
		if tlsConfig != nil {
			serveErr = httpServer.ListenAndServeTLS("", "")
		} else {
			serveErr = httpServer.ListenAndServe()
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("shutdown signal received; draining", "grace", cfg.Server.ShutdownGrace.String())
	draining.Store(true)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownGrace)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Warn("graceful shutdown did not complete in time", "error", err.Error())
		return err
	}

	// Flush telemetry AFTER the server drains: spans and metrics from the last
	// in-flight requests are only complete once those requests are. A failure
	// here costs observability of the final moments, never correctness, so it
	// is logged rather than returned.
	if err := tel.Shutdown(shutdownCtx); err != nil {
		log.Warn("telemetry did not flush cleanly", "error", err.Error())
	}

	log.Info("shutdown complete")
	return nil
}

// buildRegistry constructs one adapter per configured provider.
//
// Credentials are read from the environment here and handed to the adapter,
// which is the only component that holds them. They never reach config, the
// request context, or a log (ADR-0009, 04 §3, 14 §6).
func buildRegistry(cfg config.Config) (*provider.Registry, error) {
	var adapters []provider.Adapter

	for name, p := range cfg.Providers {
		switch p.Type {
		case anthropic.ProviderName:
			key := p.ResolveAPIKey()
			if key == "" && p.BaseURL == "" {
				// A missing credential with no local override would fail every
				// request at call time with an opaque upstream 401. Failing at
				// startup instead surfaces the misconfiguration where an
				// operator can act on it.
				return nil, fmt.Errorf(
					"provider %q: no credential found in env %q and no base_url override set",
					name, p.APIKeyEnv)
			}
			opts := []anthropic.Option{anthropic.WithAPIKey(key)}
			if p.BaseURL != "" {
				opts = append(opts, anthropic.WithBaseURL(p.BaseURL))
			}
			adapters = append(adapters, anthropic.New(opts...))

		case openai.ProviderName:
			key := p.ResolveAPIKey()
			if key == "" && p.BaseURL == "" {
				return nil, fmt.Errorf(
					"provider %q: no credential found in env %q and no base_url override set",
					name, p.APIKeyEnv)
			}
			opts := []openai.Option{openai.WithAPIKey(key)}
			if p.BaseURL != "" {
				opts = append(opts, openai.WithBaseURL(p.BaseURL))
			}
			adapters = append(adapters, openai.New(opts...))

		case gemini.ProviderName:
			key := p.ResolveAPIKey()
			if key == "" && p.BaseURL == "" {
				return nil, fmt.Errorf(
					"provider %q: no credential found in env %q and no base_url override set",
					name, p.APIKeyEnv)
			}
			opts := []gemini.Option{gemini.WithAPIKey(key)}
			if p.BaseURL != "" {
				opts = append(opts, gemini.WithBaseURL(p.BaseURL))
			}
			adapters = append(adapters, gemini.New(opts...))

		default:
			return nil, fmt.Errorf("provider %q has unknown type %q", name, p.Type)
		}
	}

	if len(adapters) == 0 {
		return nil, errors.New("no providers configured")
	}
	return provider.NewRegistry(adapters...), nil
}

func buildKeyRecords(cfg config.Config) []auth.KeyRecord {
	out := make([]auth.KeyRecord, 0, len(cfg.Auth.Keys))
	for _, k := range cfg.Auth.Keys {
		out = append(out, auth.KeyRecord{
			KeyHash: k.KeyHash,
			Principal: auth.Principal{
				Team:        k.Team,
				Product:     k.Product,
				Environment: k.Environment,
				KeyID:       k.KeyID,
				Scopes:      k.Scopes,
				PolicyRef:   k.PolicyRef,
			},
		})
	}
	return out
}

// buildCache constructs the exact-match cache (07-cache-design).
//
// Returning a nil cache is a supported outcome, not an error: CacheStage treats
// nil as a pass-through, which is what makes the tier removable per 04 §2.5.
func buildCache(cfg config.Config, health *degrade.Health) (*cache.Cache, error) {
	if !cfg.Cache.Enabled {
		return nil, nil
	}

	policy := cache.Policy{
		Enabled:             true,
		SemanticsVersion:    cfg.Cache.SemanticsVersion,
		DefaultTTL:          cfg.Cache.DefaultTTL,
		MaxTTL:              cfg.Cache.MaxTTL,
		MaxEntryBytes:       cfg.Cache.MaxEntryBytes,
		ReadOnlyTools:       cfg.Cache.ReadOnlyTools,
		KeyedMetadataFields: cfg.Cache.KeyedMetadataFields,
		KeyIncludeUser:      cfg.Cache.KeyIncludeUser,
	}

	var store cache.Store
	if len(cfg.Cache.Redis.Addrs) == 0 {
		// In-process store. Correct for local development; per-instance in a
		// fleet, so hit rate degrades with instance count and nothing is shared.
		store = cache.NewMemoryStore()
	} else {
		store = cache.NewRedisStore(redis.NewUniversalClient(&redis.UniversalOptions{
			Addrs:    cfg.Cache.Redis.Addrs,
			Password: os.Getenv(cfg.Cache.Redis.PasswordEnv),
			DB:       cfg.Cache.Redis.DB,
		}))
	}

	opts := []cache.Option{}
	if cfg.Cache.LookupTimeout > 0 {
		opts = append(opts, cache.WithLookupTimeout(cfg.Cache.LookupTimeout))
	}
	if cfg.Cache.WriteTimeout > 0 {
		opts = append(opts, cache.WithWriteTimeout(cfg.Cache.WriteTimeout))
	}
	// The ladder's cache rung. Without this the store could be down for hours
	// with /health/ready reporting ok and no request saying otherwise — the
	// cheapest rung would be the only invisible one.
	opts = append(opts, cache.WithRecorder(degrade.CacheRecorder{
		R: degrade.NewRecorder(nil, health),
	}))

	return cache.New(store, policy, opts...), nil
}

// buildLimiter constructs the token-aware rate limiter (09-rate-limiter).
//
// A nil limiter is a supported outcome: LimiterStage treats it as a
// pass-through. That is correct for a single-tenant local run and wrong for
// anything multi-tenant, which is why an empty policy is silent rather than an
// error — the operator who wants limits writes them, and the operator who does
// not should not be forced to.
func buildLimiter(cfg config.Config) (*limiter.Limiter, error) {
	if len(cfg.Limiter.Limits) == 0 && len(cfg.Limiter.Partitions) == 0 {
		return nil, nil
	}

	// The limiter shares the cache's Redis address when one is configured. Both
	// are the "Redis-class store for hot shared state" of ADR-0005; running two
	// separate deployments for them would double the operational surface for no
	// isolation benefit, since neither can function without it.
	var store limiter.Store
	if len(cfg.Cache.Redis.Addrs) == 0 {
		// In-process counters. Enforcement is then PER INSTANCE, so a fleet of N
		// instances admits up to N times the configured allowance. Acceptable for
		// local development; 09 §5 requires the shared store in a fleet.
		store = limiter.NewMemoryStore()
	} else {
		store = limiter.NewRedisStore(redis.NewUniversalClient(&redis.UniversalOptions{
			Addrs:    cfg.Cache.Redis.Addrs,
			Password: os.Getenv(cfg.Cache.Redis.PasswordEnv),
			DB:       cfg.Cache.Redis.DB,
		}), limiter.RedisOptions{})
	}

	return limiter.New(cfg.Limiter, limiter.Options{Store: store})
}

// buildSemanticCache constructs the semantic cache tier (07 §5, ADR-0007).
//
// Returning nil is the DEFAULT and is a supported outcome: CacheStage simply
// stops after the exact tier. The semantic tier asserts a similarity rather than
// an identity, so a false positive returns a confidently wrong answer — ADR-0007
// makes it opt-in for that reason, and a deployment that has not tuned its
// threshold against a measured false-positive rate should not have it on.
// buildRouter compiles the routing policy and binds it to the live signals this
// process actually has.
//
// It returns (nil, nil) when no policy is configured, which RoutingStage reads
// as "use the capability-only walk". That is what makes the routing block
// additive: adding one turns intelligent routing ON, and its absence is not an
// error.
//
// Note which signals are wired and which are not. Capabilities come from the
// registry and health from the breaker — both are in-process and free to read.
// Latency and budget are deliberately left nil: this process has no latency
// aggregator and no fast budget view yet, and Signals is explicit that an absent
// source may only degrade toward keeping traffic flowing. Wiring a stub that
// returned zero values would be worse than nil, because a zero Budget looks
// like a measured "not exhausted" reading rather than an absent one.
// buildMeter constructs the cost subsystem (15-cost-tracking).
//
// It returns (nil, nil) when no pricing is configured. That is not a
// degradation: metering OBSERVES and never enforces (15 §7.1), so a deployment
// without it takes exactly the request path it took before metering existed.
// Building a meter with an empty price table would be worse than none — every
// record would price at zero, and a confident zero is indistinguishable from a
// free request until someone reconciles against an invoice.
//
// The SINK is the deployment's choice: a warehouse loader, a Kafka topic, an
// object-store batch writer. What ships here is the in-memory sink, which makes
// spend queryable for the life of the process and is honest about being exactly
// that. Wiring a durable one is a config-and-code change of a few lines against
// the cost.Sink interface, and deliberately not something this binary guesses at.
// policyApplier is the live-swap half of reload.
type policyApplier func(*config.Config) error

// poolsFrom renders the models: block as routing pools, so an alias with no
// routing policy still routes rather than becoming an unknown model.
func poolsFrom(cfg config.Config) map[string][]routing.Candidate {
	pools := make(map[string][]routing.Candidate, len(cfg.Models))
	for name, m := range cfg.Models {
		cands := make([]routing.Candidate, 0, len(m.Candidates))
		for _, c := range m.Candidates {
			cands = append(cands, routing.Candidate{
				Provider: c.Provider, Model: c.Model, Region: c.Region,
			})
		}
		pools[name] = cands
	}
	return pools
}

func buildMeter(cfg config.Config, log *slog.Logger) (*cost.Meter, error) {
	if len(cfg.Cost.Pricing.Rates) == 0 {
		return nil, nil
	}

	sink := cost.NewMemorySink(cost.PrincipalHierarchy...)
	meter, err := cost.NewMeter(cfg.Cost, sink)
	if err != nil {
		return nil, fmt.Errorf("cost meter: %w", err)
	}

	log.Info("cost metering enabled",
		"pricing_version", cfg.Cost.Pricing.Version,
		"currency", cfg.Cost.Pricing.Currency,
		"rates", len(cfg.Cost.Pricing.Rates),
		"sink", "memory",
	)
	return meter, nil
}

func buildRouter(
	cfg config.Config,
	registry *provider.Registry,
	breaker *reliability.Breaker,
	lim *limiter.Limiter,
) (*routing.Router, *routeSignals, error) {
	if len(cfg.Routing.LogicalModels) == 0 && len(cfg.Routing.Bundles) == 0 {
		return nil, nil, nil
	}

	compiled, err := routing.Compile(cfg.Routing, routing.CompileOptions{
		Version: cfg.Version,
		Caps:    registry,
		Pools:   poolsFrom(cfg),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("routing policy: %w", err)
	}

	health := routing.NewBreakerHealth(breaker)

	// Latency and budget were nil for a long time, which left lowest-latency
	// ranking on nothing and budget eligibility never firing. Both feeds are
	// PUSH-based: they aggregate out of band and the router reads a snapshot,
	// which is 08 §5's discipline — the request path never computes a
	// percentile or queries a limiter.
	latency := routing.NewLatencyFeed(nil, routing.LatencyFeedOptions{})

	sig := routing.Signals{
		Capabilities: registry,
		Health:       health,
		Latency:      latency.Table(),
		Freshness:    cfg.Routing.Freshness,
	}

	var budget *routing.BudgetFeed
	if lim != nil {
		budget = routing.NewBudgetFeed(nil, lim, routing.BudgetFeedOptions{})
		sig.Budget = budget.View()
	}

	return routing.NewRouter(routing.NewHolder(compiled), sig, nil), &routeSignals{
		health:  health,
		latency: latency,
		budget:  budget,
	}, nil
}

// routeSignals are the router's out-of-band feeds, returned together so main
// can start one goroutine per live signal without knowing their internals.
type routeSignals struct {
	health  *routing.BreakerHealth
	latency *routing.LatencyFeed
	budget  *routing.BudgetFeed
}

// run starts every feed's refresh loop. Each returns when ctx is cancelled.
func (s *routeSignals) run(ctx context.Context, healthBound time.Duration) {
	if s == nil {
		return
	}
	if s.health != nil {
		go refreshHealth(ctx, s.health, healthBound)
	}
	if s.latency != nil {
		go s.latency.Run(ctx, 0)
	}
	if s.budget != nil {
		go s.budget.Run(ctx, 0)
	}
}

// refreshHealth keeps the router's blended health score current.
//
// The interval is the health FRESHNESS bound, halved. Refreshing at exactly the
// bound would leave every reading marginally stale by the time it was read and
// fill the decision's Stale list with noise, which is the fastest way to teach
// an operator to ignore it.
func refreshHealth(ctx context.Context, h *routing.BreakerHealth, bound time.Duration) {
	if bound <= 0 {
		bound = 15 * time.Second
	}
	t := time.NewTicker(bound / 2)
	defer t.Stop()

	h.Refresh(time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			h.Refresh(now)
		}
	}
}

func buildSemanticCache(cfg config.Config) (*semantic.Cache, error) {
	if !cfg.Cache.Enabled || !cfg.Cache.Semantic.Enabled {
		return nil, nil
	}

	client := &http.Client{Timeout: 30 * time.Second}

	embedder, err := cfg.Cache.Semantic.NewEmbedder(client)
	if err != nil {
		return nil, fmt.Errorf("semantic cache embedder: %w", err)
	}
	index, err := cfg.Cache.Semantic.NewIndex(client)
	if err != nil {
		return nil, fmt.Errorf("semantic cache index: %w", err)
	}

	opts := []semantic.Option{}
	if v, err := cfg.Cache.Semantic.NewVerifier(client); err != nil {
		return nil, fmt.Errorf("semantic cache verifier: %w", err)
	} else if v != nil {
		opts = append(opts, semantic.WithVerifier(v))
	}

	return semantic.New(embedder, index, cfg.Cache.Semantic.Policy(), opts...), nil
}

// awaitConfig blocks until the config source yields a usable snapshot, or the
// process is asked to stop.
//
// This is the retry half of ADR-0017's cold-start posture. It deliberately does
// NOT bound its patience: a cap would turn "the control plane is slow to come
// back" into the crash-loop the decision exists to avoid, and there is no
// timeout after which exiting is better than continuing to wait — the instance
// is serving nothing either way, and only one of the two states self-heals.
func awaitConfig(
	ctx context.Context,
	reloader *watch.Reloader,
	interval time.Duration,
	log *slog.Logger,
) (*config.Snapshot, error) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("shutting down before any configuration became available")
		case <-t.C:
		}

		snap, err := reloader.Prime(ctx)
		if err == nil {
			return snap, nil
		}
		// Debug rather than Error on the retries: the condition was already
		// reported once at Error, and repeating it every interval would bury
		// the recovery message in the noise of its own failure.
		log.Debug("still no configuration available", "error", err.Error())
	}
}
