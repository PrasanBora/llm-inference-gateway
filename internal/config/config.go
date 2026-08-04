// Package config defines the gateway's configuration schema and a versioned
// loader.
//
// Per ADR-0014 and 04-system-design §6, stages read from an in-process SNAPSHOT
// and never call a config store on the request path. This package provides the
// snapshot type and an atomic swap; the out-of-band refresh loop and
// last-known-good behavior land in Phase 7 (hot reload), but the shape is fixed
// now so stages are written against a snapshot from the start rather than
// retrofitted later.
package config

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/classify"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/internal/routing"
	"github.com/PrasanBora/llm-inference-gateway/internal/shed"
)

// Config is a full configuration snapshot.
type Config struct {
	// Version is a monotonic snapshot version stamped onto every telemetry
	// record, so "was this decided under stale policy?" is answerable (04 §6).
	Version int64 `yaml:"version"`

	Server    Server              `yaml:"server"`
	Providers map[string]Provider `yaml:"providers"`
	Models    map[string]Model    `yaml:"models"`
	Auth      Auth                `yaml:"auth"`
	Cache     Cache               `yaml:"cache"`

	// Classification assigns each request its workload class and its
	// correctness-floor flags (internal/classify). It is empty by default,
	// which leaves every request unclassified — and therefore ineligible for
	// the semantic cache, which is ADR-0007's opt-in expressed as a default.
	Classification classify.Policy `yaml:"classification"`

	// Limiter is the rate-limit and budget policy (09-rate-limiter). An empty
	// policy means no limits are enforced, which is correct for local
	// development and wrong for anything multi-tenant.
	Limiter limiter.Policy `yaml:"limiter"`

	// Reliability is the retry / circuit-breaker / failover policy
	// (11-failover, 12-circuit-breaker). Adapters classify failures; this
	// policy decides what to do about them, uniformly across providers.
	Reliability reliability.Config `yaml:"reliability"`

	// Routing is the intelligent-routing policy document (08-routing-engine).
	// An empty block leaves the router unconfigured, and RoutingStage falls
	// back to the capability-only walk — the routing policy is ADDITIVE, so a
	// deployment that has not written one keeps the behavior it had.
	Routing routing.Policies `yaml:"routing"`

	// Shed is overload control (internal/shed). An empty block leaves the
	// shedder unbuilt, which is the behaviour every deployment had before it
	// existed: accept work until the process falls over.
	Shed shed.Policy `yaml:"shed"`

	// Cost is the metering, pricing, and attribution policy (15-cost-tracking).
	// An empty block leaves the meter unbuilt and the request path unchanged —
	// metering is an OBSERVER, so a deployment without it loses visibility and
	// nothing else (15 §7.1).
	Cost cost.Config `yaml:"cost"`

	Telemetry Telemetry `yaml:"telemetry"`
}

// Server holds ingress settings.
type Server struct {
	Addr string `yaml:"addr"`

	// MaxRequestBytes bounds the inbound body. Oversized requests are rejected
	// at the door and never consume downstream budget (04 §2.2).
	MaxRequestBytes int64 `yaml:"max_request_bytes"`

	// RequestTimeout is the default absolute deadline for a unary request
	// (ADR-0012). It bounds the WHOLE request including every attempt, not
	// each hop.
	RequestTimeout time.Duration `yaml:"request_timeout"`

	// StreamTimeouts bound a streaming request (10 §9).
	StreamTimeouts StreamTimeouts `yaml:"stream_timeouts"`

	ShutdownGrace time.Duration `yaml:"shutdown_grace"`

	// TLS terminates transport encryption at the gateway (14 §7).
	TLS TLS `yaml:"tls"`
}

// TLS configures in-transit encryption for the inbound listener (14 §7).
//
// It is OPT-IN, and that default deserves its argument rather than an apology.
// A gateway is commonly deployed behind a mesh sidecar or an ingress controller
// that already terminates TLS, and forcing a second termination there would
// either require every operator to mint a certificate they do not need or,
// worse, encourage a self-signed default that trains people to skip
// verification. Requiring the operator to say "terminate here" keeps the
// decision visible.
//
// What is NOT optional is that plaintext be a deliberate choice. A deployment
// with this block absent should be one where something else is doing the job —
// and the startup log says which mode is in force so that assumption is
// checkable rather than assumed.
type TLS struct {
	// Enabled turns on TLS termination at this listener.
	Enabled bool `yaml:"enabled"`

	// CertFile and KeyFile are PEM paths. Both are required when Enabled.
	//
	// Paths rather than inline material: a private key in a config file is a
	// private key in version control, in a ConfigMap, and in every log that ever
	// dumps configuration (ADR-0009, 14 §6.1).
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`

	// MinVersion is the lowest TLS version accepted, as "1.2" or "1.3".
	// Empty means 1.3.
	//
	// 1.3 is the default rather than 1.2 because this is a NEW service with no
	// legacy clients to accommodate: the compatibility argument that keeps 1.2
	// alive elsewhere does not apply, and starting at the weaker setting would
	// mean nobody ever raises it.
	MinVersion string `yaml:"min_version"`

	// ClientCAFile enables mutual TLS: when set, a client must present a
	// certificate signed by this CA.
	//
	// It AUGMENTS API-key authentication rather than replacing it. A client
	// certificate proves which machine is calling; the API key resolves which
	// principal is calling, and the principal is what every quota, budget, and
	// cache scope in this gateway is keyed by (14 §4).
	ClientCAFile string `yaml:"client_ca_file"`
}

// StreamTimeouts are the three distinct stream deadlines (10 §9). They are
// separate because they detect different failures: a provider that never
// starts, a provider that stalls mid-generation, and a generation that runs
// unboundedly long.
type StreamTimeouts struct {
	TimeToFirstToken time.Duration `yaml:"time_to_first_token"`
	InterTokenIdle   time.Duration `yaml:"inter_token_idle"`
	TotalDuration    time.Duration `yaml:"total_duration"`
}

// Provider is one configured upstream.
type Provider struct {
	// Type selects the adapter implementation.
	Type string `yaml:"type"`

	// BaseURL overrides the provider endpoint — used to point at the mock
	// provider server in local development and tests.
	BaseURL string `yaml:"base_url"`

	// APIKeyEnv names the environment variable holding the credential.
	//
	// The key itself is NEVER in config (ADR-0009, 14 §6): config is
	// version-controlled and widely readable, and a credential in it is a
	// credential leaked. Only the indirection lives here.
	APIKeyEnv string `yaml:"api_key_env"`
}

// Model maps a LOGICAL model id to an ordered candidate list (ADR-0008).
//
// This indirection is what makes provider migration a config change with zero
// caller-code change: the caller asks for "chat-default" forever, and which
// concrete model answers is data.
type Model struct {
	Description string      `yaml:"description"`
	Candidates  []Candidate `yaml:"candidates"`
	Status      string      `yaml:"status"`
	SunsetDate  string      `yaml:"sunset_date"`
}

// Candidate is one concrete target in a logical model's failover order.
type Candidate struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	Region   string `yaml:"region"`
}

// Cache configures the exact-match cache (07-cache-design).
type Cache struct {
	// Enabled is the kill switch. The exact tier is safe enough to default on
	// (07 §12.1) — unlike the semantic tier, it asserts an identity rather than
	// a similarity — but a switch that can turn it off without a redeploy is
	// part of the degradation ladder (04 §9).
	Enabled bool `yaml:"enabled"`

	// SemanticsVersion participates in every key. Bumping it invalidates the
	// whole cache globally, which is the escape hatch when a keying bug ships:
	// entries written under the old semantics can no longer be read.
	SemanticsVersion string `yaml:"semantics_version"`

	DefaultTTL time.Duration `yaml:"default_ttl"`

	// MaxTTL is a ceiling, not a default. A per-request directive may only
	// SHORTEN the lifetime (07 §8.1) — letting a caller extend it would let one
	// tenant pin stale entries for everyone sharing the scope.
	MaxTTL time.Duration `yaml:"max_ttl"`

	MaxEntryBytes int `yaml:"max_entry_bytes"`

	// LookupTimeout bounds the read (07 §9.4). Exceeding it is a MISS, never an
	// error — the cache is an accelerator and may never fail a request.
	LookupTimeout time.Duration `yaml:"lookup_timeout"`
	WriteTimeout  time.Duration `yaml:"write_timeout"`

	// ReadOnlyTools lists tools an operator certifies as side-effect free.
	// 07 §6.2 requires this be classified EXPLICITLY, never assumed, so a
	// request declaring any other tool is ineligible: caching a response that
	// triggered a side effect would replay the side effect's consequence
	// without the side effect.
	ReadOnlyTools []string `yaml:"read_only_tools"`

	// KeyedMetadataFields and KeyIncludeUser promote normally-excluded fields
	// into the key. Both default off because both partition the cache and can
	// drive hit rate to zero — 07 §4.2 names this as the over-keying hazard.
	KeyedMetadataFields []string `yaml:"keyed_metadata_fields"`
	KeyIncludeUser      bool     `yaml:"key_include_user"`

	Redis CacheRedis `yaml:"redis"`

	// Semantic is the second cache tier (07 §5, ADR-0007). It defaults OFF and
	// must: the exact tier asserts an identity, the semantic tier asserts a
	// similarity, and a false positive there returns a confidently wrong answer.
	// ADR-0007 makes it opt-in and safe-class gated for exactly that reason.
	Semantic semantic.Config `yaml:"semantic"`
}

// CacheRedis configures the shared store backing the cache (ADR-0005).
type CacheRedis struct {
	// Addrs empty means use an in-process store. That is correct for local
	// development and tests, and wrong for a fleet — an in-process cache is
	// per-instance, so the hit rate falls off with instance count and nothing
	// is shared. Production sets this.
	Addrs []string `yaml:"addrs"`

	// PasswordEnv names the environment variable holding the password. The
	// password itself is never in config (ADR-0009).
	PasswordEnv string `yaml:"password_env"`
	DB          int    `yaml:"db"`
}

// Auth configures credential resolution.
type Auth struct {
	// Keys is the static key list used for local development. Production
	// resolves keys from the control plane instead (14 §6).
	Keys []Key `yaml:"keys"`
}

// Key is one static credential record. KeyHash is the hex SHA-256 of the key;
// the plaintext is never stored.
type Key struct {
	KeyID       string   `yaml:"key_id"`
	KeyHash     string   `yaml:"key_hash"`
	Team        string   `yaml:"team"`
	Product     string   `yaml:"product"`
	Environment string   `yaml:"environment"`
	Scopes      []string `yaml:"scopes"`
	PolicyRef   string   `yaml:"policy_ref"`
}

// Telemetry configures observability output.
type Telemetry struct {
	// LogLevel is one of debug, info, warn, error.
	LogLevel string `yaml:"log_level"`

	// LogPrompts gates prompt/completion logging. It defaults to FALSE and
	// must stay that way: prompt content is the most sensitive data the
	// gateway touches, and logging it is opt-in and governed (13 §6, 14 §7).
	LogPrompts bool `yaml:"log_prompts"`

	// Enabled turns on OTel traces and metrics (ADR-0010). It defaults to
	// FALSE so that neither tests nor a bare `make run` require a collector;
	// structured logging is unconditional and does not depend on this.
	Enabled bool `yaml:"enabled"`

	// Environment is the deployment stage stamped on every span and metric. It
	// is a low-cardinality dimension on the 13 §3 allowlist.
	Environment string `yaml:"environment"`

	// OTLPEndpoint is the collector address. Leaving it empty lets the SDK read
	// OTEL_EXPORTER_OTLP_ENDPOINT, which deploy/docker-compose.yaml already
	// sets — so the dev environment needs no config change.
	OTLPEndpoint string `yaml:"otlp_endpoint"`

	// OTLPInsecure disables transport security. Acceptable for a collector on
	// the same host or pod network; never across a trust boundary.
	OTLPInsecure bool `yaml:"otlp_insecure"`

	// TraceSampleRatio is the head-based sampling ratio (13 §5.3). Traces are
	// the most expensive signal per request, and 13 §11 makes retention cost a
	// first-class concern, so this is a cost dial rather than a detail.
	TraceSampleRatio float64 `yaml:"trace_sample_ratio"`

	MetricInterval time.Duration `yaml:"metric_interval"`
	ExportTimeout  time.Duration `yaml:"export_timeout"`
	BatchTimeout   time.Duration `yaml:"batch_timeout"`

	// MaxQueueSize and MaxExportBatchSize bound the telemetry buffer. They are
	// the mechanism behind "buffer then drop" (04 §2.9): a bounded queue is
	// what makes a dead collector cost dropped spans instead of blocked
	// requests.
	MaxQueueSize       int `yaml:"max_queue_size"`
	MaxExportBatchSize int `yaml:"max_export_batch_size"`

	// CardinalityLimit is the SDK-enforced ceiling on distinct metric attribute
	// sets (13 §3.5) — the third layer under the code-level allowlist and the
	// collector's drop processor. A cardinality blowout is a cost incident, so
	// it gets defense in depth.
	CardinalityLimit int `yaml:"cardinality_limit"`
}

// Defaults returns a configuration with every field set to a safe value.
func Defaults() Config {
	return Config{
		Version: 1,
		Server: Server{
			Addr:            ":8080",
			MaxRequestBytes: 4 << 20, // 4 MiB
			RequestTimeout:  60 * time.Second,
			StreamTimeouts: StreamTimeouts{
				TimeToFirstToken: 30 * time.Second,
				InterTokenIdle:   30 * time.Second,
				TotalDuration:    10 * time.Minute,
			},
			ShutdownGrace: 30 * time.Second,
		},
		Providers: map[string]Provider{},
		Models:    map[string]Model{},
		Cache: Cache{
			Enabled:          true,
			SemanticsVersion: "1",
			DefaultTTL:       time.Hour,
			MaxTTL:           24 * time.Hour,
			MaxEntryBytes:    1 << 20,
			LookupTimeout:    50 * time.Millisecond,
			WriteTimeout:     2 * time.Second,
		},
		Telemetry: Telemetry{LogLevel: "info", LogPrompts: false},
	}
}

// Parse decodes and validates configuration bytes, layering them over Defaults.
//
// It exists separately from Load because the reloader must distinguish two
// failures that Load collapses into one opaque error:
//
//   - "cannot READ the source" — an unreachable config store. That is a
//     staleness condition (04 §9.2): keep serving last-known-good, record a
//     degradation, retry. It self-heals.
//   - "read it, but it is INVALID" — an operator typo. That is reject-and-keep
//     (04 §6.1): the previous snapshot is retained and a human must fix it.
//
// Treating the second as the first would keep silently serving stale policy
// while a broken config sat unnoticed in the store; treating the first as the
// second would alarm on a transient blip. The reloader needs the distinction,
// so the seam is here rather than duplicated there.
func Parse(raw []byte) (Config, error) {
	cfg := Defaults()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

// Load reads and validates a configuration file, layering it over Defaults.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Validate checks internal consistency.
//
// It fails on a dangling reference rather than at request time, because a
// logical model pointing at an unconfigured provider is a policy error the
// operator can fix now, and a no_viable_route error at 3am is one they cannot.
func (c Config) Validate() error {
	if len(c.Models) == 0 {
		return fmt.Errorf("at least one logical model must be configured")
	}
	for name, m := range c.Models {
		if len(m.Candidates) == 0 {
			return fmt.Errorf("logical model %q has no candidates", name)
		}
		for i, cand := range m.Candidates {
			if cand.Provider == "" || cand.Model == "" {
				return fmt.Errorf("logical model %q candidate %d must set provider and model", name, i)
			}
			if _, ok := c.Providers[cand.Provider]; !ok {
				return fmt.Errorf("logical model %q candidate %d references unconfigured provider %q",
					name, i, cand.Provider)
			}
		}
	}
	for name, p := range c.Providers {
		if p.Type == "" {
			return fmt.Errorf("provider %q must set type", name)
		}
	}
	for i, k := range c.Auth.Keys {
		if k.KeyHash == "" {
			return fmt.Errorf("auth key %d must set key_hash", i)
		}
		if k.Team == "" || k.Product == "" || k.Environment == "" {
			return fmt.Errorf("auth key %d must set team, product, and environment", i)
		}
	}
	if err := c.Classification.Validate(); err != nil {
		return err
	}
	if err := c.Server.TLS.validate(); err != nil {
		return err
	}

	// A semantic safe_class that no rule ever assigns is a tier that is on,
	// configured, calibrated — and permanently inert. That failure is invisible
	// at runtime (every request simply misses), so it is caught at load instead.
	if c.Cache.Semantic.Enabled {
		if err := c.checkSemanticClassesAreAssignable(); err != nil {
			return err
		}
	}
	return nil
}

// checkSemanticClassesAreAssignable reports a semantic allowlist that the
// classification table cannot satisfy.
func (c Config) checkSemanticClassesAreAssignable() error {
	assigned := make(map[string]bool, len(c.Classification.Rules))
	for _, r := range c.Classification.Rules {
		assigned[r.Class] = true
	}
	for _, class := range c.Cache.Semantic.SafeClasses {
		if !assigned[class] {
			return fmt.Errorf("cache.semantic.safe_classes lists %q but no "+
				"classification rule assigns that class; the semantic tier would "+
				"never serve a hit", class)
		}
	}
	return nil
}

// ResolveAPIKey reads a provider credential from the environment.
func (p Provider) ResolveAPIKey() string {
	if p.APIKeyEnv == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(p.APIKeyEnv))
}

// Snapshot holds the active configuration behind an atomic pointer.
//
// Stages read via Load() with no locking, which keeps config access off the
// latency budget; a refresh swaps the whole pointer atomically so no request
// ever observes a half-applied configuration (04 §6).
type Snapshot struct {
	v atomic.Pointer[Config]
}

// NewSnapshot seeds a snapshot.
func NewSnapshot(c Config) *Snapshot {
	s := &Snapshot{}
	s.v.Store(&c)
	return s
}

// Load returns the active configuration.
func (s *Snapshot) Load() *Config { return s.v.Load() }

// Store atomically swaps in a new configuration.
func (s *Snapshot) Store(c Config) { s.v.Store(&c) }

// validate rejects a TLS block that would fail at bind rather than at load.
//
// The distinction matters operationally: a config error caught here fails the
// process at startup with a message naming the file, while the same error caught
// at bind fails it after the health endpoints have already been advertised — so
// an orchestrator may have routed traffic at it first.
func (t TLS) validate() error {
	if !t.Enabled {
		// A cert configured but not enabled is almost always a half-finished
		// rollout, and silently serving plaintext from it is the worst way to
		// find that out.
		if t.CertFile != "" || t.KeyFile != "" || t.ClientCAFile != "" {
			return fmt.Errorf("server.tls has cert/key/client_ca set but enabled is false; " +
				"the listener would serve plaintext")
		}
		return nil
	}
	if t.CertFile == "" || t.KeyFile == "" {
		return fmt.Errorf("server.tls.enabled is true but cert_file and key_file are not both set")
	}
	switch t.MinVersion {
	case "", "1.3", "1.2":
	default:
		return fmt.Errorf("server.tls.min_version %q is not one of \"1.2\", \"1.3\"", t.MinVersion)
	}
	return nil
}

// TLSConfig renders the crypto/tls configuration, or nil when TLS is off.
//
// It reads the certificate and the client CA from disk, so a missing or
// unreadable file is an error HERE — at startup — rather than a handshake
// failure discovered by the first client.
func (t TLS) TLSConfig() (*tls.Config, error) {
	if !t.Enabled {
		return nil, nil
	}

	cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("server.tls: load key pair: %w", err)
	}

	min := uint16(tls.VersionTLS13)
	if t.MinVersion == "1.2" {
		min = tls.VersionTLS12
	}

	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   min,
	}

	if t.ClientCAFile == "" {
		return cfg, nil
	}

	pem, err := os.ReadFile(t.ClientCAFile)
	if err != nil {
		return nil, fmt.Errorf("server.tls: read client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		// A CA file that parsed to nothing would produce a pool that verifies
		// no client at all, which presents as a total outage with a confusing
		// message. Refusing here names the actual problem.
		return nil, fmt.Errorf("server.tls: client CA file %q contains no certificates", t.ClientCAFile)
	}
	cfg.ClientCAs = pool
	// RequireAndVerifyClientCert, not VerifyClientCertIfGiven: a mutual-TLS
	// setting that accepts an absent certificate is not mutual TLS, it is a
	// suggestion.
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	return cfg, nil
}
