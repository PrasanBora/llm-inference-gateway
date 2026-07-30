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
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "config/gateway.yaml", "path to the configuration file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	log := obs.NewLogger(cfg.Telemetry.LogLevel)
	snap := config.NewSnapshot(cfg)

	registry, err := buildRegistry(cfg)
	if err != nil {
		return err
	}

	authn := auth.NewAuthenticator(auth.NewStaticStore(buildKeyRecords(cfg)))

	rootCtx := context.Background()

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

	// draining gates readiness during graceful shutdown. A draining instance
	// must fail readiness so the load balancer stops sending it new work, while
	// staying live long enough to finish in-flight streams (04 §9, Phase 7).
	var draining atomic.Bool
	srv := ingress.NewServer(snap, registry, authn, log, tel, func() bool { return !draining.Load() })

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
