// Package watch refreshes the in-process config snapshot out of band and holds
// the last-known-good one (04-system-design §6, ADR-0014).
//
// It implements the four properties that make hot reload safe rather than merely
// convenient, each of which turns a class of operator mistake into a
// non-event:
//
//   - Validate before swap, always. An invalid snapshot is rejected and the
//     previous one retained (04 §6.1's defense in depth). Without this, a typo in
//     a policy file becomes an outage, and hot reload becomes the mechanism that
//     propagates it fleet-wide in seconds (ADR-0008's named risk).
//   - Last-known-good under source outage. A running instance keeps serving its
//     last good snapshot indefinitely and says so, rather than failing requests
//     because the control plane is down (04 §9.2).
//   - Fail-closed cold start. An instance that has NEVER had a good snapshot
//     refuses to serve, because a default policy nobody authored could over-spend
//     or breach residency (04 §6.3, ADR-0014). Last-known-good is continuity, not
//     a baked-in fallback — it only helps an instance that once had a good
//     snapshot, so the design has to say what happens to one that never did.
//   - Version monotonicity. A snapshot whose version is not greater than the
//     current one is refused, so a stale read from a replicated store cannot roll
//     policy backwards (04 §6.1: versions are immutable and monotonic).
package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
)

// ErrUnchanged tells the reloader a source proved nothing changed, so there is
// nothing to validate or swap.
var ErrUnchanged = errors.New("config unchanged")

// ErrUnavailable marks a source that could not be READ at all — the config store
// is unreachable, the file is gone, the credential was rejected.
//
// The distinction from every other error is the most load-bearing line in this
// package, because the two take opposite rungs of 04 §9. Unreachable is §9.2:
// keep serving last-known-good, raise a staleness alarm, and expect it to clear
// itself. Readable-but-invalid is §6.1: keep the prior snapshot and raise an
// OPERATOR alarm, because nothing clears it until a human edits the policy.
// Collapsing them would mean either paging an operator for a network blip or
// silently riding out a broken policy under a staleness metric nobody escalates.
var ErrUnavailable = errors.New("config source unavailable")

// Source is where snapshots come from.
//
// The interface exists so a control-plane HTTP source drops in later without the
// reloader learning about it: 04 §6.1 has the data plane watching a versioned
// store, and a local file is the development stand-in for that store, not the
// design. Everything above this seam — validation, monotonicity, last-known-good,
// the health rung — is source-independent and stays put.
type Source interface {
	// Fetch returns the source's current configuration.
	//
	// It returns ErrUnchanged when it can cheaply prove nothing has changed since
	// its last successful Fetch, wraps ErrUnavailable when the source could not
	// be read, and returns a plain error when the bytes were readable but did not
	// parse or validate. Returning ErrUnchanged is an optimization the reloader
	// does not depend on: the monotonicity gate makes a redundant Fetch a no-op.
	Fetch(ctx context.Context) (config.Config, error)

	// Describe names the source for logs and the readiness body.
	Describe() string
}

// FileSource reads config from a local path, polled.
//
// Polling over fsnotify, deliberately, and not as the lazy choice:
//
//   - The deployment target is a container, and the config arrives as a mounted
//     ConfigMap or bind mount. Kubernetes updates a ConfigMap volume by writing a
//     new timestamped directory and swapping a `..data` SYMLINK, so an inotify
//     watch registered on the file's inode never fires — the inode it is watching
//     is not the one the name now resolves to. Getting a watch to work means
//     watching the parent directory and correctly handling CREATE/RENAME/REMOVE
//     against a hidden directory whose layout is an implementation detail of the
//     kubelet. Across a bind mount from a host filesystem, inotify may not
//     propagate at all.
//   - inotify watches are a per-host kernel resource under
//     fs.inotify.max_user_watches, and exhaustion presents as a watch that simply
//     never fires. That is the worst possible failure mode for a config
//     refresher: you believe you have hot reload, you do not, and you find out
//     during the incident where you needed to pull a provider.
//   - A poll's staleness bound is its interval, by construction. A watch's bound
//     when the watch silently fails is unbounded. 04 §6.1 asks for "watch
//     (preferred) or bounded poll" — and the watch it prefers is the control
//     plane's subscribe channel, which this file's Source seam admits later,
//     not inotify on a local path.
//   - It costs one read of a few KB per interval and adds no dependency, against
//     a constraint to prefer the standard library.
//
// Change detection is a digest of the bytes rather than mtime+size. Two writes
// within the filesystem's mtime granularity, or an edit that happens to preserve
// the length, are exactly the cases a test produces and an operator eventually
// hits; a digest has no false negative and the read already happened.
type FileSource struct {
	path string

	mu     sync.Mutex
	digest string
}

// NewFileSource builds a Source over a config file path.
func NewFileSource(path string) *FileSource { return &FileSource{path: path} }

// Describe implements Source.
func (f *FileSource) Describe() string { return "file:" + f.path }

// Fetch implements Source.
//
// It does not call config.Load, even though that would be the obvious reuse:
// Load wraps a read failure and a parse failure into the same opaque error, and
// this package's whole classification rests on telling them apart. So the read
// happens here (where it can be classified and digested) and the parse repeats
// Load's layering over Defaults — which is the one thing to keep in step if
// Load's body ever changes. A config.Parse([]byte) seam in the config package
// would remove the duplication; it does not exist yet.
func (f *FileSource) Fetch(_ context.Context) (config.Config, error) {
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return config.Config{}, fmt.Errorf("%w: read %s: %w", ErrUnavailable, f.path, err)
	}

	sum := sha256.Sum256(raw)
	d := hex.EncodeToString(sum[:])

	f.mu.Lock()
	unchanged := d == f.digest
	f.mu.Unlock()
	if unchanged {
		return config.Config{}, ErrUnchanged
	}

	cfg, err := parse(raw)
	if err != nil {
		// The digest is NOT recorded for bytes that failed to parse, so the next
		// poll re-reads and re-reports them. Recording it would report the
		// operator's broken policy exactly once and then go quiet, which reads
		// like the problem resolved itself.
		return config.Config{}, fmt.Errorf("config %s: %w", f.path, err)
	}

	f.mu.Lock()
	f.digest = d
	f.mu.Unlock()
	return cfg, nil
}

// parse decodes config bytes over the package defaults and validates them.
func parse(raw []byte) (config.Config, error) {
	cfg := config.Defaults()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return config.Config{}, fmt.Errorf("parse: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, fmt.Errorf("invalid: %w", err)
	}
	return cfg, nil
}
