package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// theSecret is deliberately distinctive so a substring search for it is
// conclusive: if it appears anywhere in any rendering, a real key would have too.
const theSecret = "sk-live-51NEVERLOGME-4f3a9c1e7b2d"

func testCredential() Credential {
	return NewCredential(acctOpenAIProd, theSecret, "v7")
}

// TestCredentialRedactsUnderEveryFormattingVerb is the assertion 14 §6.5 asks
// for: "secrets are typed/wrapped so they do not serialize into log output …
// rather than by reviewer vigilance". Stringer alone covers %v and %s; %q, %x
// and %#v bypass it and reach the fields, which is why Credential implements
// fmt.Formatter and why this table lists the verbs a Stringer-only type would
// leak through.
func TestCredentialRedactsUnderEveryFormattingVerb(t *testing.T) {
	cred := testCredential()

	verbs := []struct {
		name  string
		verb  string
		leaky bool // true for verbs a Stringer-only implementation would leak
	}{
		{name: "default", verb: "%v"},
		{name: "string", verb: "%s"},
		{name: "plus-v-adds-field-names", verb: "%+v", leaky: true},
		{name: "sharp-v-prints-unexported-fields", verb: "%#v", leaky: true},
		{name: "quoted", verb: "%q", leaky: true},
		{name: "hex", verb: "%x", leaky: true},
		{name: "upper-hex", verb: "%X", leaky: true},
		{name: "wrong-verb-for-the-type", verb: "%d", leaky: true},
	}

	for _, tc := range verbs {
		t.Run(tc.name, func(t *testing.T) {
			for _, subject := range []struct {
				what string
				val  any
			}{
				{"value", cred},
				{"pointer", &cred},
				{"struct field", struct{ Auth Credential }{cred}},
				{"slice element", []Credential{cred}},
				{"map value", map[string]Credential{"openai": cred}},
			} {
				got := fmt.Sprintf(tc.verb, subject.val)
				if strings.Contains(got, theSecret) {
					t.Errorf("%s of a %s leaked the secret: %s", tc.verb, subject.what, got)
				}
				if !strings.Contains(got, "REDACTED") {
					t.Errorf("%s of a %s = %q, want a REDACTED marker", tc.verb, subject.what, got)
				}
			}
		})
	}
}

// TestCredentialRedactsUnderStringAndGoString covers the two methods a human
// reaches for directly, independently of fmt's dispatch.
func TestCredentialRedactsUnderStringAndGoString(t *testing.T) {
	cred := testCredential()
	for name, got := range map[string]string{"String": cred.String(), "GoString": cred.GoString()} {
		if strings.Contains(got, theSecret) {
			t.Errorf("%s() leaked the secret: %s", name, got)
		}
		if !strings.Contains(got, "REDACTED") {
			t.Errorf("%s() = %q, want a REDACTED marker", name, got)
		}
		if !strings.Contains(got, acctOpenAIProd.String()) {
			t.Errorf("%s() = %q, want the account named for diagnosis", name, got)
		}
	}
}

// TestCredentialRedactsUnderSerialisation covers the encoders, because 14 §6.5's
// prohibition is on logs, telemetry, error messages, traces AND cache — and
// everything but the first reaches a credential through a marshaller rather than
// through fmt.
func TestCredentialRedactsUnderSerialisation(t *testing.T) {
	cred := testCredential()

	cases := []struct {
		name string
		emit func() (string, error)
	}{
		{"json.Marshal of the credential", func() (string, error) {
			b, err := json.Marshal(cred)
			return string(b), err
		}},
		{"json.Marshal of a struct holding one", func() (string, error) {
			b, err := json.Marshal(struct {
				Provider string     `json:"provider"`
				Auth     Credential `json:"auth"`
			}{"openai", cred})
			return string(b), err
		}},
		{"json.MarshalIndent", func() (string, error) {
			b, err := json.MarshalIndent(map[string]Credential{"k": cred}, "", "  ")
			return string(b), err
		}},
		{"MarshalText", func() (string, error) {
			b, err := cred.MarshalText()
			return string(b), err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.emit()
			if err != nil {
				t.Fatalf("emit: %v", err)
			}
			if strings.Contains(got, theSecret) {
				t.Errorf("leaked the secret: %s", got)
			}
			if !strings.Contains(got, "REDACTED") {
				t.Errorf("got %q, want a REDACTED marker", got)
			}
		})
	}
}

// TestCredentialRedactsUnderSlog exercises the path that actually matters in
// production, including the case obs.NewLogger's name-based ReplaceAttr backstop
// cannot catch: an attribute named something innocuous.
func TestCredentialRedactsUnderSlog(t *testing.T) {
	cases := []struct {
		name string
		attr slog.Attr
	}{
		{"attribute named like a secret", slog.Any("api_key", testCredential())},
		{"attribute named innocuously", slog.Any("upstream_auth", testCredential())},
		{"nested in a group", slog.Group("provider", slog.Any("cred", testCredential()))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			slog.New(slog.NewJSONHandler(&buf, nil)).LogAttrs(t.Context(), slog.LevelInfo, "outbound", tc.attr)
			out := buf.String()
			if strings.Contains(out, theSecret) {
				t.Errorf("slog leaked the secret: %s", out)
			}
			if !strings.Contains(out, testCredential().Fingerprint()) {
				t.Errorf("slog output %q dropped the fingerprint, which is what makes the line useful", out)
			}
		})
	}
}

// TestCredentialHasNoReadableFields pins the structural half of the guarantee.
// Every rendering method above can be correct and still be routed around by a
// reflection-based encoder if a field is exported, so the absence of exported
// fields is asserted directly rather than assumed.
func TestCredentialHasNoReadableFields(t *testing.T) {
	rt := reflect.TypeOf(Credential{})
	for i := range rt.NumField() {
		if f := rt.Field(i); f.IsExported() {
			t.Errorf("Credential.%s is exported; a reflection-based encoder can read it", f.Name)
		}
	}
}

// TestRevealRequiresTheBoundAccount is the type-system half of 14 §6.3: a
// credential cannot be handed to a provider account it was not issued for
// without the call site explicitly naming that account.
func TestRevealRequiresTheBoundAccount(t *testing.T) {
	cred := NewCredential(acctOpenAIProd, theSecret, "v7")

	cases := []struct {
		name    string
		ask     Account
		want    string
		wantErr error
	}{
		{name: "the bound account reveals the value", ask: acctOpenAIProd, want: theSecret},
		{name: "another provider is refused", ask: acctAnthropic, wantErr: ErrAccountMismatch},
		{name: "another account on the same provider is refused", ask: acctOpenAIEU, wantErr: ErrAccountMismatch},
		{name: "the zero account is refused", ask: Account{}, wantErr: ErrAccountMismatch},
		{name: "a provider-only match is refused", ask: Account{Provider: "openai"}, wantErr: ErrAccountMismatch},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cred.Reveal(tc.ask)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Reveal(%s) error = %v, want %v", tc.ask, err, tc.wantErr)
				}
				if got != "" {
					t.Errorf("Reveal(%s) returned a value alongside its error", tc.ask)
				}
				if strings.Contains(err.Error(), theSecret) {
					t.Errorf("the mismatch error leaked the secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Reveal(%s): %v", tc.ask, err)
			}
			if got != tc.want {
				t.Errorf("Reveal(%s) = %q, want the bound value", tc.ask, got)
			}
		})
	}
}

// TestZeroCredentialIsUnusableAndRendersSafely covers the value Get returns
// alongside a fail-closed error. It must be inert rather than merely empty: a
// caller that ignores the error and calls Reveal must still not get a string.
func TestZeroCredentialIsUnusableAndRendersSafely(t *testing.T) {
	var zero Credential
	now := time.Now()

	if !zero.IsZero() {
		t.Error("the zero Credential does not report IsZero")
	}
	if zero.IsUsable(now) {
		t.Error("the zero Credential reports usable; a caller ignoring the error would send an empty key")
	}
	if zero.IsStale(now) {
		t.Error("the zero Credential reports stale; it is absent, which is a different rung")
	}
	if got, err := zero.Reveal(acctOpenAIProd); err == nil || got != "" {
		t.Errorf("Reveal on the zero Credential = %q, %v; want empty and an error", got, err)
	}
	if fp := zero.Fingerprint(); fp != "" {
		t.Errorf("Fingerprint of the zero Credential = %q, want empty", fp)
	}
	if s := fmt.Sprintf("%v %#v %q", zero, zero, zero); !strings.Contains(s, "<unset>") {
		t.Errorf("zero Credential renders as %q, want an explicit unset marker", s)
	}
	if zero.Age(now) != 0 {
		t.Error("the zero Credential reports a non-zero age")
	}
}

// TestFingerprintIdentifiesTheValueWithoutRevealingIt pins the property that
// makes fingerprints publishable at all: they distinguish values, they are
// stable across processes, and they are not the value.
func TestFingerprintIdentifiesTheValueWithoutRevealingIt(t *testing.T) {
	a := NewCredential(acctOpenAIProd, theSecret, "v7")
	sameValue := NewCredential(acctAnthropic, theSecret, "other-version")
	rotated := NewCredential(acctOpenAIProd, theSecret+"-rotated", "v8")

	if a.Fingerprint() != sameValue.Fingerprint() {
		t.Error("the same secret fingerprints differently across accounts; fleet convergence becomes unobservable")
	}
	if a.Fingerprint() == rotated.Fingerprint() {
		t.Error("a rotated secret fingerprints identically; a rotation would look like a no-op")
	}
	if strings.Contains(a.Fingerprint(), theSecret) {
		t.Errorf("the fingerprint contains the secret: %s", a.Fingerprint())
	}
	if !strings.HasPrefix(a.Fingerprint(), "sha256:") {
		t.Errorf("fingerprint %q lacks the sha256: prefix that marks it as not-a-key", a.Fingerprint())
	}
	if got, want := len(a.Fingerprint()), len("sha256:")+fingerprintHexLen; got != want {
		t.Errorf("fingerprint length = %d, want %d; a longer digest is a better offline-confirmation oracle for no operational gain", got, want)
	}
}

// TestStalenessHorizonsAreIndependent asserts the split the package doc argues
// for: past the soft horizon a credential is stale AND still usable, and only
// the hard horizon makes it unusable.
func TestStalenessHorizonsAreIndependent(t *testing.T) {
	t0 := time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)
	cred := NewCredential(acctOpenAIProd, theSecret, "v7").
		withLifetime(t0, t0.Add(time.Minute), t0.Add(10*time.Minute))

	cases := []struct {
		name        string
		at          time.Time
		wantStale   bool
		wantUsable  bool
		description string
	}{
		{name: "fresh", at: t0.Add(30 * time.Second), wantStale: false, wantUsable: true},
		{name: "past the soft horizon it is stale but served", at: t0.Add(5 * time.Minute), wantStale: true, wantUsable: true},
		{name: "just inside the hard horizon it is still served", at: t0.Add(10 * time.Minute), wantStale: true, wantUsable: true},
		{name: "past the hard horizon it is refused", at: t0.Add(10*time.Minute + time.Nanosecond), wantStale: true, wantUsable: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cred.IsStale(tc.at); got != tc.wantStale {
				t.Errorf("IsStale = %v, want %v", got, tc.wantStale)
			}
			if got := cred.IsUsable(tc.at); got != tc.wantUsable {
				t.Errorf("IsUsable = %v, want %v", got, tc.wantUsable)
			}
		})
	}
}

// TestUnstampedCredentialIsNeverStale keeps a Store's own result from reporting
// as degraded. Nobody has made a lifetime claim about it, so there is nothing to
// be stale against.
func TestUnstampedCredentialIsNeverStale(t *testing.T) {
	cred := NewCredential(acctOpenAIProd, theSecret, "")
	far := time.Now().Add(1000 * time.Hour)
	if cred.IsStale(far) {
		t.Error("an unstamped credential reports stale")
	}
	if !cred.IsUsable(far) {
		t.Error("an unstamped credential reports unusable")
	}
}

// TestAccountValidateRejectsUnsafeNames covers both reasons the charset is
// narrow: path traversal in FileStore and label injection in telemetry.
func TestAccountValidateRejectsUnsafeNames(t *testing.T) {
	cases := []struct {
		name string
		acct Account
		ok   bool
	}{
		{name: "ordinary account", acct: Account{Provider: "openai", ID: "prod"}, ok: true},
		{name: "dots dashes and underscores are legal", acct: Account{Provider: "azure-openai", ID: "eu_west.1"}, ok: true},
		{name: "missing provider", acct: Account{ID: "prod"}},
		{name: "missing id", acct: Account{Provider: "openai"}},
		{name: "zero account", acct: Account{}},
		{name: "traversal in the id", acct: Account{Provider: "openai", ID: ".."}},
		{name: "traversal in the provider", acct: Account{Provider: "..", ID: "prod"}},
		{name: "current directory as a name", acct: Account{Provider: "openai", ID: "."}},
		{name: "separator in the id", acct: Account{Provider: "openai", ID: "../../etc/shadow"}},
		{name: "separator in the provider", acct: Account{Provider: "a/b", ID: "prod"}},
		{name: "newline for log injection", acct: Account{Provider: "openai", ID: "prod\nlevel=info"}},
		{name: "null byte", acct: Account{Provider: "openai", ID: "prod\x00"}},
		{name: "space", acct: Account{Provider: "open ai", ID: "prod"}},
		{name: "over the length bound", acct: Account{Provider: "openai", ID: strings.Repeat("a", 65)}},
		{name: "at the length bound", acct: Account{Provider: "openai", ID: strings.Repeat("a", 64)}, ok: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.acct.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("Validate() = nil, want an error")
			}
		})
	}
}

// TestAccountStringIsUnambiguous guards the rendering used as a metric label and
// in every error message.
func TestAccountStringIsUnambiguous(t *testing.T) {
	if got, want := acctOpenAIProd.String(), "openai/prod"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	if got, want := (Account{}).String(), "<unset>"; got != want {
		t.Errorf("zero Account renders %q, want %q", got, want)
	}
	if acctOpenAIProd == acctOpenAIEU {
		t.Error("two accounts on one provider compare equal; they would share a cache entry")
	}
}
