package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
)

func TestValidateCatchesDanglingReferences(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "no models",
			cfg:  Config{Providers: map[string]Provider{"p": {Type: "anthropic"}}},
			want: "at least one logical model",
		},
		{
			name: "model with no candidates",
			cfg: Config{
				Providers: map[string]Provider{"p": {Type: "anthropic"}},
				Models:    map[string]Model{"m": {}},
			},
			want: "no candidates",
		},
		{
			// The whole point of validating at startup: a logical model pointing
			// at an unconfigured provider is a policy error an operator can fix
			// now, and a no_viable_route at 3am is one they cannot.
			name: "candidate references an unconfigured provider",
			cfg: Config{
				Providers: map[string]Provider{"configured": {Type: "anthropic"}},
				Models: map[string]Model{"m": {
					Candidates: []Candidate{{Provider: "ghost", Model: "x"}},
				}},
			},
			want: "unconfigured provider",
		},
		{
			name: "candidate missing model",
			cfg: Config{
				Providers: map[string]Provider{"p": {Type: "anthropic"}},
				Models: map[string]Model{"m": {
					Candidates: []Candidate{{Provider: "p"}},
				}},
			},
			want: "must set provider and model",
		},
		{
			name: "provider missing type",
			cfg: Config{
				Providers: map[string]Provider{"p": {}},
				Models: map[string]Model{"m": {
					Candidates: []Candidate{{Provider: "p", Model: "x"}},
				}},
			},
			want: "must set type",
		},
		{
			name: "key missing attribution dimensions",
			cfg: Config{
				Providers: map[string]Provider{"p": {Type: "anthropic"}},
				Models: map[string]Model{"m": {
					Candidates: []Candidate{{Provider: "p", Model: "x"}},
				}},
				Auth: Auth{Keys: []Key{{KeyHash: "abc", Team: "t"}}},
			},
			want: "team, product, and environment",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatalf("expected an error mentioning %q", tc.want)
			}
			if !contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestLoadLayersOverDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")

	body := `
version: 42
server:
  addr: ":9999"
providers:
  anthropic:
    type: anthropic
    api_key_env: TEST_KEY_VAR
models:
  chat-default:
    candidates:
      - provider: anthropic
        model: claude-sonnet-5
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.Version != 42 || cfg.Server.Addr != ":9999" {
		t.Errorf("explicit values not applied: %+v", cfg.Server)
	}
	// Unset fields must fall back to the defaults rather than to zero values —
	// a zero MaxRequestBytes would reject every request.
	if cfg.Server.MaxRequestBytes != Defaults().Server.MaxRequestBytes {
		t.Errorf("max_request_bytes = %d, want the default",
			cfg.Server.MaxRequestBytes)
	}
	if cfg.Server.StreamTimeouts.InterTokenIdle == 0 {
		t.Error("stream timeouts fell back to zero instead of the defaults")
	}
	// Prompt logging must default to off (13 §6, 14 §7).
	if cfg.Telemetry.LogPrompts {
		t.Error("log_prompts defaulted to true; it must be opt-in")
	}
}

// Credentials are referenced indirectly and resolved from the environment
// (ADR-0009). The config file never holds the key itself.
func TestResolveAPIKeyReadsFromEnvironment(t *testing.T) {
	t.Setenv("GATEWAY_TEST_PROVIDER_KEY", "  secret-value  ")

	p := Provider{APIKeyEnv: "GATEWAY_TEST_PROVIDER_KEY"}
	if got := p.ResolveAPIKey(); got != "secret-value" {
		t.Errorf("ResolveAPIKey() = %q, want the trimmed env value", got)
	}

	if got := (Provider{}).ResolveAPIKey(); got != "" {
		t.Errorf("a provider with no api_key_env returned %q", got)
	}
}

// Stages read the snapshot with no locking; a swap must be atomic so no request
// observes a half-applied configuration (04 §6).
func TestSnapshotSwapIsAtomic(t *testing.T) {
	first := Defaults()
	first.Version = 1
	snap := NewSnapshot(first)

	if snap.Load().Version != 1 {
		t.Fatalf("version = %d, want 1", snap.Load().Version)
	}

	second := Defaults()
	second.Version = 2
	snap.Store(second)

	if got := snap.Load().Version; got != 2 {
		t.Errorf("version after swap = %d, want 2", got)
	}
}

func TestLoadRejectsAnInvalidFile(t *testing.T) {
	dir := t.TempDir()

	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("::not yaml::"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Load(bad); err == nil {
		t.Error("expected an error for malformed YAML")
	}

	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("expected an error for a missing file")
	}
}

// TestShippedExampleConfigsLoadAndValidate guards the file a reader opens first.
//
// The example configs are documentation that executes. A key renamed in Go
// without being renamed here produces a file that looks authoritative and
// silently drops the section — which is worse than a file that fails to parse,
// because nothing tells the reader their policy is not in force.
func TestShippedExampleConfigsLoadAndValidate(t *testing.T) {
	for _, path := range []string{
		"../../config/gateway.yaml",
		"../../deploy/config/gateway.yaml",
	} {
		t.Run(filepath.Base(filepath.Dir(path))+"/"+filepath.Base(path), func(t *testing.T) {
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load(%s): %v", path, err)
			}
			if err := cfg.Validate(); err != nil {
				t.Fatalf("Validate(%s): %v", path, err)
			}
		})
	}
}

// TestExampleClassificationAssignsTheClassItDocuments closes the loop between
// the example config and the semantic tier it is meant to demonstrate.
//
// Load + Validate would pass on a rules table that matched nothing at all. This
// asserts the example actually classifies the principal it describes, so the
// file cannot drift into being a syntactically valid no-op.
func TestExampleClassificationAssignsTheClassItDocuments(t *testing.T) {
	cfg, err := Load("../../config/gateway.yaml")
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	v := cfg.Classification.Classify(
		auth.Principal{Team: "support", Product: "helpdesk", Environment: "prod"},
		"chat-default")
	if v.Class != "faq" {
		t.Errorf("class = %q, want faq — the documented FAQ rule does not fire", v.Class)
	}
	if v.MaxStaleness != 24*time.Hour {
		t.Errorf("max staleness = %v, want 24h", v.MaxStaleness)
	}

	// The high-stakes rule is listed first precisely so it wins over any broader
	// rule below it. If ordering ever stopped mattering, this is where it shows.
	hs := cfg.Classification.Classify(
		auth.Principal{Team: "payments", Product: "billing", Environment: "prod"},
		"chat-default")
	if !hs.HighStakes {
		t.Errorf("verdict = %+v, want high_stakes for a billing workload", hs)
	}
}

// --- TLS ---------------------------------------------------------------

// TestTLSValidationCatchesHalfFinishedRollouts covers the failure mode that a
// bind-time check would miss: a config that LOOKS configured for TLS and
// silently serves plaintext.
func TestTLSValidationCatchesHalfFinishedRollouts(t *testing.T) {
	tests := []struct {
		name string
		tls  TLS
		ok   bool
	}{
		{name: "absent is legal — something else may terminate", tls: TLS{}, ok: true},
		{
			name: "enabled with a key pair",
			tls:  TLS{Enabled: true, CertFile: "c.pem", KeyFile: "k.pem"},
			ok:   true,
		},
		{
			name: "cert set but not enabled would serve plaintext",
			tls:  TLS{CertFile: "c.pem", KeyFile: "k.pem"},
			ok:   false,
		},
		{
			name: "enabled without a key pair cannot bind",
			tls:  TLS{Enabled: true, CertFile: "c.pem"},
			ok:   false,
		},
		{
			name: "an unknown minimum version is a typo, not a policy",
			tls:  TLS{Enabled: true, CertFile: "c.pem", KeyFile: "k.pem", MinVersion: "1.1"},
			ok:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.tls.validate()
			if tc.ok && err != nil {
				t.Fatalf("validate() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("validate() = nil, want an error")
			}
		})
	}
}

// TestTLSConfigDefaultsToOneThree locks in the default. A new service has no
// legacy clients, so the compatibility argument that keeps 1.2 alive elsewhere
// does not apply — and a default nobody revisits is the one that ships forever.
func TestTLSConfigDefaultsToOneThree(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeTestKeyPair(t, dir)

	cfg, err := TLS{Enabled: true, CertFile: certPath, KeyFile: keyPath}.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Errorf("min version = %#x, want TLS 1.3", cfg.MinVersion)
	}
	if cfg.ClientAuth != tls.NoClientCert {
		t.Errorf("client auth = %v with no CA configured, want none", cfg.ClientAuth)
	}

	// And 1.2 is reachable when a deployment genuinely needs it.
	cfg12, err := TLS{
		Enabled: true, CertFile: certPath, KeyFile: keyPath, MinVersion: "1.2",
	}.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig(1.2): %v", err)
	}
	if cfg12.MinVersion != tls.VersionTLS12 {
		t.Errorf("min version = %#x, want TLS 1.2", cfg12.MinVersion)
	}
}

// TestMutualTLSRequiresAndVerifies is the property that separates mutual TLS
// from a suggestion: a setting that accepts an absent client certificate is not
// mutual authentication.
func TestMutualTLSRequiresAndVerifies(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeTestKeyPair(t, dir)

	cfg, err := TLS{
		Enabled: true, CertFile: certPath, KeyFile: keyPath, ClientCAFile: certPath,
	}.TLSConfig()
	if err != nil {
		t.Fatalf("TLSConfig: %v", err)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("client auth = %v, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil {
		t.Error("no client CA pool was built")
	}
}

// TestAnUnparseableClientCAIsRefused guards a total outage with a confusing
// message: a CA file that parses to nothing yields a pool that verifies no
// client at all.
func TestAnUnparseableClientCAIsRefused(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeTestKeyPair(t, dir)

	junk := filepath.Join(dir, "not-a-ca.pem")
	if err := os.WriteFile(junk, []byte("this is not a certificate\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := TLS{
		Enabled: true, CertFile: certPath, KeyFile: keyPath, ClientCAFile: junk,
	}.TLSConfig()
	if err == nil {
		t.Fatal("TLSConfig accepted a CA file containing no certificates")
	}
}

// writeTestKeyPair mints a throwaway self-signed certificate.
func writeTestKeyPair(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}
