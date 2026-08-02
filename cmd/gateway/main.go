// Command gateway runs the LLM inference gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/gemini"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"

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
	reloader, err := watch.New(watch.NewFileSource(*configPath), watch.Options{
		Settings: watch.Settings{Interval: *reloadInterval, LKGPath: *lkgPath},
		Health:   health,
		Log:      bootLog,
	})
	if err != nil {
		return err
	}

	// Prime before any reader. Per ADR-0017 the preference order is
	// source -> persisted last-known-good -> neither, and only the third case
	// leaves us with no snapshot at all.
	snap, err := reloader.Prime(rootCtx)
	if err != nil {
		// Rung 3: no config and no proof we ever had one. ADR-0017 chooses to
		// START and stay UNREADY rather than exit — exiting crash-loops and
		// never self-heals, while an unready instance recovers by itself the
		// moment the config store returns. Readiness gating, not process death,
		// is what keeps traffic off an unconfigured instance.
		//
		// Serving requires a snapshot, so today that means we cannot proceed;
		// the retry-while-unready loop is the remaining half of ADR-0017 and is
		// noted in TODO. Failing here is the conservative interim behaviour.
		return fmt.Errorf("no configuration available at startup and no last-known-good: %w", err)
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

	cch, err := buildCache(cfg)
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
	exec := reliability.NewExecutor(cfg.Reliability, reliability.NewBreaker(cfg.Reliability.Breaker))

	// draining gates readiness during graceful shutdown. A draining instance
	// must fail readiness so the load balancer stops sending it new work, while
	// staying live long enough to finish in-flight streams (04 §9, Phase 7).
	var draining atomic.Bool
	srv := ingress.NewServer(snap, registry, authn, log, tel, cch, sem, lim, health, exec, func() bool { return !draining.Load() })

	httpServer := &http.Server{
		Addr:    cfg.Server.Addr,
		Handler: srv.Handler(),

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

	errCh := make(chan error, 1)
	go func() {
		log.Info("gateway listening",
			"addr", cfg.Server.Addr,
			"version", ingress.Version,
			"policy_version", cfg.Version,
			"providers", len(cfg.Providers),
			"logical_models", len(cfg.Models),
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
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
func buildCache(cfg config.Config) (*cache.Cache, error) {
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
