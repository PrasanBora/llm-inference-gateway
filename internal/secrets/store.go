package secrets

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EnvStore reads credentials from process environment variables.
//
// # What it is, honestly
//
// This is what the gateway does TODAY: config.Provider.APIKeyEnv names a
// variable and config.Provider.ResolveAPIKey calls os.Getenv on it. Putting that
// behind the Store interface is the whole reason this type exists — the pipeline
// can be cut over to the custody layer, gaining the cache, the rotation loop, the
// revocation path, the redaction and the fail-closed posture, WITHOUT waiting for
// a vault to be provisioned. Everything above this type is a strict superset of
// the status quo.
//
// # It does not satisfy 14 §6.1
//
// Stated plainly rather than buried: 14 §6.1 requires provider keys to live in "a
// dedicated secrets management system", "never in application config,
// environment variables baked into images, source control, or — ever — logs".
// This store is the environment-variable case that sentence names.
//
// One distinction is worth drawing, because it decides whether this is a
// stopgap or a defect. A variable BAKED INTO AN IMAGE is a credential in an
// artifact — copied to every registry, every cache, every developer laptop that
// pulls it — and is the failure 14 §6.1 is about. A variable INJECTED AT RUNTIME
// from a Kubernetes Secret or a systemd credential is a different object: it
// exists only in the process, and the custodian is the orchestrator. That second
// shape is a defensible interim; the first is not, and nothing here can tell them
// apart. So this store is honest interim plumbing behind a real seam, and the
// vault implementation the seam exists for is still owed.
//
// # It cannot rotate
//
// A process cannot observe a change to its own environment, so every Fetch
// returns the same value for the life of the process. The rotation machinery
// above still runs and is still correct — it simply never observes a new value,
// and a rotation therefore requires a restart. This is exactly 01 §4.4's "a
// rotation misses a service and breaks it", and it is the strongest argument
// available for finishing the vault implementation. Fetch re-reads os.Getenv
// every time anyway, both because it costs nothing and because tests
// (t.Setenv) are the one caller for which the environment does change.
type EnvStore struct {
	vars map[Account]string
}

// NewEnvStore maps accounts to the environment variables holding their
// credentials. The mapping is copied, so a caller mutating its map afterwards
// cannot race a concurrent Fetch.
func NewEnvStore(vars map[Account]string) *EnvStore {
	cp := make(map[Account]string, len(vars))
	for a, v := range vars {
		cp[a] = v
	}
	return &EnvStore{vars: cp}
}

// Name identifies the custodian.
func (s *EnvStore) Name() string { return "env" }

// Fetch reads the account's variable from the current environment.
//
// An unset OR blank variable is ErrNotFound, not an empty success. A blank
// credential is never a legitimate configuration, and an exported-but-empty
// variable is the commonest way a deployment "has" a key it does not have — a
// `export OPENAI_API_KEY=$MISSPELLED` in a wrapper script. Reporting it as
// not-found puts the operator in front of the config instead of in front of a
// provider's 401 page.
func (s *EnvStore) Fetch(_ context.Context, a Account) (Credential, error) {
	if err := a.Validate(); err != nil {
		return Credential{}, err
	}
	name, ok := s.vars[a]
	if !ok {
		return Credential{}, fmt.Errorf("secrets/env: %s has no api_key_env mapping: %w", a, ErrNotFound)
	}
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		// The variable NAME is safe to name and is the only useful thing to say;
		// the value is what we do not have.
		return Credential{}, fmt.Errorf("secrets/env: %s is unset or blank for %s: %w", name, a, ErrNotFound)
	}
	// Version is empty: the environment has no version concept. Credential's
	// fingerprint stands in, which is why Snapshot reports both.
	return NewCredential(a, value, ""), nil
}

// FileStore reads credentials from a directory tree, one file per account, at
// dir/<provider>/<id>.
//
// # What it is for
//
// Local development and tests, where standing up a vault is disproportionate and
// exporting keys into a shell profile is how they end up in shell history and
// dotfile backups. It is also, not incidentally, the exact shape a Kubernetes
// projected Secret volume or a Docker secret takes, so a deployment that mounts
// its credentials as files can use this store as-is.
//
// It does not satisfy 14 §6.1 either, and for a sharper reason than EnvStore: a
// credential on a disk is a credential in every backup and snapshot of that
// disk. It is offered for local use and as a mount-consumer, not as a production
// custodian.
//
// # Path handling
//
// The account components are validated (Account.Validate) before they are joined
// into a path, so "../../etc/shadow" is not a filterable input but an
// unrepresentable one. That check lives on Account rather than here, because the
// next store that builds a path from an account should inherit it rather than
// remember it.
type FileStore struct {
	dir string

	// requireOwnerOnly refuses a credential file that group or other can read.
	requireOwnerOnly bool
}

// FileOption configures a FileStore.
type FileOption func(*FileStore)

// RequireOwnerOnly makes Fetch refuse any credential file whose mode grants read
// access beyond its owner.
//
// It is OFF by default, which looks backwards for a security control and is not.
// The commonest real deployment of this store is a Kubernetes projected Secret
// volume, whose files land 0644 by default and whose mode an application cannot
// change. Defaulting the check on would refuse the one production-shaped use of
// this store, and a control that must be disabled to deploy is a control that
// gets disabled everywhere including where it mattered. On for a developer
// directory, off for a mount.
func RequireOwnerOnly() FileOption {
	return func(s *FileStore) { s.requireOwnerOnly = true }
}

// NewFileStore builds a store over a credentials directory.
//
// The directory must exist at construction. Checking now rather than at first
// Fetch means a typo'd path is a startup failure instead of a fail-closed
// provider discovered under traffic.
func NewFileStore(dir string, opts ...FileOption) (*FileStore, error) {
	if dir == "" {
		return nil, errors.New("secrets/file: credentials directory must be set")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("secrets/file: resolving %q: %w", dir, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("secrets/file: credentials directory %q: %w", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("secrets/file: %q is not a directory", abs)
	}
	s := &FileStore{dir: abs}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// Name identifies the custodian, including the directory, so a fail-closed error
// says which tree to go look in.
func (s *FileStore) Name() string { return "file:" + s.dir }

// Fetch reads dir/<provider>/<id>.
//
// The contents are whitespace-trimmed. A trailing newline is what every editor
// and every `echo` writes, and an untrimmed one is a header value with a control
// character in it — at best an unexplainable 401, at worst a header-injection
// shape. Trimming is not tidiness here; it removes a class of bug whose symptom
// points at the provider.
func (s *FileStore) Fetch(_ context.Context, a Account) (Credential, error) {
	if err := a.Validate(); err != nil {
		return Credential{}, err
	}
	path := filepath.Join(s.dir, a.Provider, a.ID)

	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Credential{}, fmt.Errorf("secrets/file: %s: no credential file at %q: %w", a, path, ErrNotFound)
	case err != nil:
		return Credential{}, fmt.Errorf("secrets/file: %s: %w: %w", a, ErrUnavailable, err)
	case info.IsDir():
		return Credential{}, fmt.Errorf("secrets/file: %s: %q is a directory: %w", a, path, ErrNotFound)
	}
	if s.requireOwnerOnly && info.Mode().Perm()&0o077 != 0 {
		// Refused rather than warned. A warning about a credential file the whole
		// machine can read is a warning nobody reads, and the operator asked for
		// this check by passing RequireOwnerOnly.
		return Credential{}, fmt.Errorf("secrets/file: %s: %q is mode %#o; require_owner_only demands 0600 or stricter: %w",
			a, path, info.Mode().Perm(), ErrNotFound)
	}

	// #nosec G304 -- path is filepath.Join of an operator-supplied base directory
	// and two account components already constrained by Account.Validate to
	// [A-Za-z0-9._-] with "." and ".." rejected, so it cannot escape s.dir.
	raw, err := os.ReadFile(path)
	if err != nil {
		return Credential{}, fmt.Errorf("secrets/file: %s: %w: %w", a, ErrUnavailable, err)
	}
	value := strings.TrimSpace(string(raw))
	if value == "" {
		return Credential{}, fmt.Errorf("secrets/file: %s: %q is empty: %w", a, path, ErrNotFound)
	}

	// The modification time is the closest thing a filesystem has to a secret
	// version: it changes exactly when the value is rewritten, which is what a
	// rotation looks like here. It is not authoritative — a copy preserving mtime
	// would lie — so Snapshot reports it alongside the fingerprint rather than
	// instead of it.
	return NewCredential(a, value, info.ModTime().UTC().Format(time.RFC3339Nano)), nil
}
