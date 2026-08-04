package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnvStoreFetchesTheMappedVariable(t *testing.T) {
	t.Setenv("GATEWAY_TEST_OPENAI_KEY", theSecret)

	s := NewEnvStore(map[Account]string{acctOpenAIProd: "GATEWAY_TEST_OPENAI_KEY"})
	if s.Name() != "env" {
		t.Errorf("Name() = %q, want %q", s.Name(), "env")
	}

	cred, err := s.Fetch(t.Context(), acctOpenAIProd)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	got, err := cred.Reveal(acctOpenAIProd)
	if err != nil {
		t.Fatalf("Reveal: %v", err)
	}
	if got != theSecret {
		t.Errorf("Fetch returned %q", got)
	}
	if cred.Account() != acctOpenAIProd {
		t.Errorf("credential bound to %s, want %s", cred.Account(), acctOpenAIProd)
	}
}

// TestEnvStoreRejectsUnusableConfigurations covers the shapes that would
// otherwise produce an empty Authorization header and a 401 diagnosed at the
// provider.
func TestEnvStoreRejectsUnusableConfigurations(t *testing.T) {
	t.Setenv("GATEWAY_TEST_SET", theSecret)
	t.Setenv("GATEWAY_TEST_BLANK", "")
	t.Setenv("GATEWAY_TEST_WHITESPACE", "   \n\t ")
	t.Setenv("GATEWAY_TEST_PADDED", "  "+theSecret+"\n")

	vars := map[Account]string{
		acctOpenAIProd: "GATEWAY_TEST_SET",
		acctOpenAIEU:   "GATEWAY_TEST_BLANK",
		acctAnthropic:  "GATEWAY_TEST_WHITESPACE",
	}
	s := NewEnvStore(vars)

	cases := []struct {
		name    string
		acct    Account
		want    string
		wantErr error
	}{
		{name: "a set variable", acct: acctOpenAIProd, want: theSecret},
		{name: "an exported but empty variable is not-found, not an empty success", acct: acctOpenAIEU, wantErr: ErrNotFound},
		{name: "a whitespace-only variable is not-found", acct: acctAnthropic, wantErr: ErrNotFound},
		{name: "an account with no mapping is not-found", acct: Account{Provider: "gemini", ID: "prod"}, wantErr: ErrNotFound},
		{name: "an invalid account is rejected before any lookup", acct: Account{Provider: "openai"}, wantErr: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cred, err := s.Fetch(t.Context(), tc.acct)
			if tc.want != "" {
				if err != nil {
					t.Fatalf("Fetch: %v", err)
				}
				got, _ := cred.Reveal(tc.acct)
				if got != tc.want {
					t.Errorf("Fetch = %q, want %q", got, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatal("Fetch succeeded")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want it to wrap %v", err, tc.wantErr)
			}
			if !cred.IsZero() {
				t.Error("a failed Fetch returned a non-zero credential")
			}
		})
	}
}

// TestEnvStoreTrimsSurroundingWhitespace. A trailing newline in an Authorization
// header value is at best an unexplainable 401 and at worst a header-injection
// shape, and it is what every `echo` and every editor writes.
func TestEnvStoreTrimsSurroundingWhitespace(t *testing.T) {
	t.Setenv("GATEWAY_TEST_PADDED", "  "+theSecret+"\n")
	s := NewEnvStore(map[Account]string{acctOpenAIProd: "GATEWAY_TEST_PADDED"})
	cred, err := s.Fetch(t.Context(), acctOpenAIProd)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got, _ := cred.Reveal(acctOpenAIProd); got != theSecret {
		t.Errorf("Fetch = %q, want the value with surrounding whitespace removed", got)
	}
}

// TestEnvStoreReadsTheEnvironmentOnEveryFetch. The value is not captured at
// construction, both because it costs nothing to re-read and because the
// rotation machinery above must be exercised against a store whose answers can
// change.
func TestEnvStoreReadsTheEnvironmentOnEveryFetch(t *testing.T) {
	t.Setenv("GATEWAY_TEST_ROTATING", "key-v1")
	s := NewEnvStore(map[Account]string{acctOpenAIProd: "GATEWAY_TEST_ROTATING"})

	first, err := s.Fetch(t.Context(), acctOpenAIProd)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	t.Setenv("GATEWAY_TEST_ROTATING", "key-v2")
	second, err := s.Fetch(t.Context(), acctOpenAIProd)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	a, _ := first.Reveal(acctOpenAIProd)
	b, _ := second.Reveal(acctOpenAIProd)
	if a != "key-v1" || b != "key-v2" {
		t.Errorf("got %q then %q; the store captured its value at construction", a, b)
	}
}

// TestEnvStoreMappingIsCopiedAtConstruction keeps a caller's later mutation from
// racing a concurrent Fetch on the refresher.
func TestEnvStoreMappingIsCopiedAtConstruction(t *testing.T) {
	t.Setenv("GATEWAY_TEST_ONE", "one")
	vars := map[Account]string{acctOpenAIProd: "GATEWAY_TEST_ONE"}
	s := NewEnvStore(vars)
	delete(vars, acctOpenAIProd)
	vars[acctAnthropic] = "GATEWAY_TEST_ONE"

	if _, err := s.Fetch(t.Context(), acctOpenAIProd); err != nil {
		t.Errorf("mutating the caller's map changed the store: %v", err)
	}
	if _, err := s.Fetch(t.Context(), acctAnthropic); err == nil {
		t.Error("mutating the caller's map added a mapping to the store")
	}
}

// writeCredFile lays down dir/<provider>/<id> with the given contents and mode.
func writeCredFile(t *testing.T, dir string, a Account, contents string, mode os.FileMode) string {
	t.Helper()
	sub := filepath.Join(dir, a.Provider)
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(sub, a.ID)
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatalf("write: %v", err)
	}
	// WriteFile applies the umask, so the mode is set explicitly afterwards —
	// otherwise the world-readable case under test silently becomes 0600 on a
	// developer machine with a strict umask and the assertion passes vacuously.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	return path
}

func TestFileStoreReadsAndTrimsTheCredentialFile(t *testing.T) {
	dir := t.TempDir()
	writeCredFile(t, dir, acctOpenAIProd, theSecret+"\n", 0o600)

	s, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if !strings.HasPrefix(s.Name(), "file:") {
		t.Errorf("Name() = %q, want it to identify the directory", s.Name())
	}

	cred, err := s.Fetch(t.Context(), acctOpenAIProd)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	got, err := cred.Reveal(acctOpenAIProd)
	if err != nil {
		t.Fatalf("Reveal: %v", err)
	}
	if got != theSecret {
		t.Errorf("Fetch = %q, want the trimmed file contents", got)
	}
	if cred.Version() == "" {
		t.Error("Fetch returned no version; a rotation would be indistinguishable from a re-read")
	}
}

func TestFileStoreRejectsUnusableLookups(t *testing.T) {
	dir := t.TempDir()
	writeCredFile(t, dir, acctOpenAIProd, theSecret, 0o600)
	writeCredFile(t, dir, acctOpenAIEU, "   \n", 0o600)
	if err := os.MkdirAll(filepath.Join(dir, "anthropic", "prod"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	s, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	cases := []struct {
		name    string
		acct    Account
		wantErr error
	}{
		{name: "a missing file", acct: Account{Provider: "gemini", ID: "prod"}, wantErr: ErrNotFound},
		{name: "an empty file", acct: acctOpenAIEU, wantErr: ErrNotFound},
		{name: "a directory where a file belongs", acct: acctAnthropic, wantErr: ErrNotFound},
		{name: "an account with no id", acct: Account{Provider: "openai"}},
		{name: "a traversal in the id", acct: Account{Provider: "openai", ID: "../../etc/passwd"}},
		{name: "a traversal in the provider", acct: Account{Provider: "..", ID: "prod"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cred, err := s.Fetch(t.Context(), tc.acct)
			if err == nil {
				t.Fatal("Fetch succeeded")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want it to wrap %v", err, tc.wantErr)
			}
			if !cred.IsZero() {
				t.Error("a failed Fetch returned a non-zero credential")
			}
		})
	}
}

// TestFileStoreCannotEscapeItsDirectory pins that path traversal is
// unrepresentable rather than filtered: the account name is rejected by
// Account.Validate before any path is built, so a readable file one level up is
// still unreachable.
func TestFileStoreCannotEscapeItsDirectory(t *testing.T) {
	root := t.TempDir()
	creds := filepath.Join(root, "creds")
	if err := os.MkdirAll(creds, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("SHOULD-NOT-BE-REACHABLE"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	s, err := NewFileStore(creds)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	for _, a := range []Account{
		{Provider: "..", ID: "outside"},
		{Provider: ".", ID: "../outside"},
		{Provider: "openai", ID: "../../outside"},
		{Provider: "openai/../..", ID: "outside"},
	} {
		cred, err := s.Fetch(t.Context(), a)
		if err == nil {
			t.Errorf("Fetch(%v) succeeded; the store escaped its directory", a)
		}
		if v, _ := cred.Reveal(a); strings.Contains(v, "SHOULD-NOT-BE-REACHABLE") {
			t.Fatalf("Fetch(%v) read a file outside the credentials directory", a)
		}
	}
}

// TestFileStoreOwnerOnlyModeIsOptInAndEnforced covers both halves of the
// argument on RequireOwnerOnly: the check is real when asked for, and it is off
// by default because a Kubernetes projected Secret lands 0644 and a control that
// must be disabled to deploy is a control that gets disabled everywhere.
func TestFileStoreOwnerOnlyModeIsOptInAndEnforced(t *testing.T) {
	cases := []struct {
		name    string
		mode    os.FileMode
		require bool
		wantErr bool
	}{
		{name: "owner-only file, check off", mode: 0o600},
		{name: "owner-only file, check on", mode: 0o600, require: true},
		{name: "group-readable file, check off (a projected secret volume)", mode: 0o640},
		{name: "group-readable file, check on", mode: 0o640, require: true, wantErr: true},
		{name: "world-readable file, check off", mode: 0o644},
		{name: "world-readable file, check on", mode: 0o644, require: true, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeCredFile(t, dir, acctOpenAIProd, theSecret, tc.mode)

			var opts []FileOption
			if tc.require {
				opts = append(opts, RequireOwnerOnly())
			}
			s, err := NewFileStore(dir, opts...)
			if err != nil {
				t.Fatalf("NewFileStore: %v", err)
			}

			_, err = s.Fetch(t.Context(), acctOpenAIProd)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Fetch succeeded on a mode %#o file with require_owner_only", tc.mode)
				}
				if !errors.Is(err, ErrNotFound) {
					t.Errorf("error = %v, want it to wrap ErrNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
		})
	}
}

func TestNewFileStoreValidatesItsDirectory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	cases := []struct {
		name string
		dir  string
		ok   bool
	}{
		{name: "an existing directory", dir: dir, ok: true},
		{name: "an empty path", dir: ""},
		{name: "a path that does not exist", dir: filepath.Join(dir, "nope")},
		{name: "a file rather than a directory", dir: file},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewFileStore(tc.dir)
			if tc.ok != (err == nil) {
				t.Fatalf("NewFileStore(%q) = %v", tc.dir, err)
			}
		})
	}
}

// TestStoreErrorsNeverContainTheSecret is the 14 §6.5 assertion applied to the
// error paths, which is where a well-meaning "context" argument usually puts a
// value that should never have left the process.
func TestStoreErrorsNeverContainTheSecret(t *testing.T) {
	t.Setenv("GATEWAY_TEST_LEAKY", theSecret)
	dir := t.TempDir()
	writeCredFile(t, dir, acctOpenAIProd, theSecret, 0o644)

	fileStore, err := NewFileStore(dir, RequireOwnerOnly())
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	envStore := NewEnvStore(map[Account]string{acctOpenAIProd: "GATEWAY_TEST_LEAKY"})

	stores := map[string]Store{"env": envStore, "file": fileStore}
	badAccounts := []Account{
		{Provider: "openai", ID: "../escape"},
		{Provider: "gemini", ID: "unmapped"},
		acctOpenAIProd, // fails the mode check on the file store, succeeds on env
	}

	for name, s := range stores {
		for _, a := range badAccounts {
			cred, err := s.Fetch(t.Context(), a)
			rendered := cred.String()
			if err != nil {
				rendered += " " + err.Error()
			}
			if strings.Contains(rendered, theSecret) {
				t.Errorf("%s store leaked the secret for %v: %s", name, a, rendered)
			}
		}
	}
}

// TestFileStoreRotatesThroughTheCache is the end-to-end rotation: a real store,
// a file rewritten underneath it, and 14 §6.2's promise that the rotation costs
// nothing — no restart, no failed request, and the old value retained for the
// overlap window.
func TestFileStoreRotatesThroughTheCache(t *testing.T) {
	dir := t.TempDir()
	writeCredFile(t, dir, acctOpenAIProd, "key-v1", 0o600)
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	clk := newTestClock()
	c, err := newTestCache(store, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Warm(t.Context(), acctOpenAIProd); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
		t.Fatalf("served %q before rotation", got)
	}

	// The operator rewrites the file. No restart, no signal, no config change.
	writeCredFile(t, dir, acctOpenAIProd, "key-v2\n", 0o600)
	clk.advance(2 * time.Minute)
	c.Tick(t.Context())

	if got := revealed(t, c, acctOpenAIProd); got != "key-v2" {
		t.Errorf("served %q after the rotation, want the new value", got)
	}
	if c.Stats().Rotations != 1 {
		t.Errorf("rotations = %d, want 1", c.Stats().Rotations)
	}
	prev, ok := c.Overlap(acctOpenAIProd)
	if !ok {
		t.Fatal("no overlap recorded after a real rotation")
	}
	if got, _ := prev.Reveal(acctOpenAIProd); got != "key-v1" {
		t.Errorf("overlap holds %q, want the superseded value", got)
	}

	// The file disappearing does not take the account down: see
	// TestNotFoundDoesNotEvictAnAlreadyCachedCredential.
	if err := os.Remove(filepath.Join(dir, acctOpenAIProd.Provider, acctOpenAIProd.ID)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	clk.advance(2 * time.Minute)
	c.Tick(t.Context())
	if got := revealed(t, c, acctOpenAIProd); got != "key-v2" {
		t.Errorf("served %q after the credential file vanished, want the last known good value", got)
	}
}
