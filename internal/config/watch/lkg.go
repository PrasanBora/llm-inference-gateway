package watch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
)

// ErrNoLastKnownGood is returned by Prime when neither the source nor the
// persisted last-known-good snapshot yields a valid config.
//
// It is the fail-closed cold start of 04 §6.3 and ADR-0014, and it is a distinct
// error so a caller can act on it deliberately. The design has two defensible
// responses and they differ operationally, so this package refuses to pick:
// 04 §6.3 says the instance "waits, unready, until it can fetch a snapshot",
// which under an orchestrator means a pod that stays out of the load balancer and
// recovers by itself when the store returns; exiting instead surfaces the problem
// as a crash loop, which is louder and gets noticed sooner but never self-heals.
// What is NOT defensible, and what this error exists to make impossible by
// omission, is starting anyway on Defaults(): serving traffic under a policy
// nobody authored is worse than not serving.
var ErrNoLastKnownGood = errors.New("no last-known-good configuration")

// lkgStore persists the last-known-good snapshot to disk.
//
// Persistence is what makes last-known-good survive a RESTART, which is the case
// that actually happens: a bad policy lands in the store, an instance is
// rescheduled minutes later while the store is still serving that policy or is
// down entirely, and an in-memory-only last-known-good is gone exactly when it
// was needed. 04 §6.3 covers "store unreachable, instance is newly started" by
// staying unready; a persisted snapshot lets that instance come up serving
// instead, which is strictly better and costs one small file.
type lkgStore struct{ path string }

// write persists a validated snapshot.
//
// The write is temp-file-then-rename in the SAME directory, so a crash mid-write
// cannot leave a half-written file where a future cold start would read it: the
// rename is atomic within a filesystem, and a temp file elsewhere would make it a
// copy instead. A last-known-good that can be corrupted by an ill-timed SIGKILL
// is worse than none, because it would be trusted.
func (s lkgStore) write(cfg config.Config) error {
	if s.path == "" {
		return nil
	}

	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal last-known-good: %w", err)
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create last-known-good dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".lkg-*")
	if err != nil {
		return fmt.Errorf("create last-known-good temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup of the temp file on any failure below. After a
	// successful rename the name no longer exists and the Remove is a harmless
	// no-op, which is why it is not conditional.
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write last-known-good: %w", err)
	}
	// Sync before rename: the rename orders the directory entry, not the file's
	// contents. Without it a host crash can leave the new name pointing at a
	// zero-length file — visible, trusted, and empty.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync last-known-good: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close last-known-good: %w", err)
	}
	// 0o600: the snapshot holds routing policy, budgets, and key HASHES. No
	// plaintext credential is ever in config (ADR-0009), so this is not secret
	// material, but it is not world-readable either.
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("chmod last-known-good: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("rename last-known-good into place: %w", err)
	}
	return nil
}

// read loads the persisted snapshot.
//
// It re-validates rather than trusting the file. The file was valid when written,
// but "written by this binary" is not the same as "written by THIS version of
// this binary": an operator who rolls back to a build with a stricter Validate
// must not have the older binary accept a snapshot it would reject from the
// source. Validating on read makes the cold-start path obey exactly the same gate
// as the hot path.
func (s lkgStore) read() (config.Config, error) {
	if s.path == "" {
		return config.Config{}, fmt.Errorf("%w: no lkg_path configured", ErrUnavailable)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return config.Config{}, fmt.Errorf("%w: read last-known-good %s: %w", ErrUnavailable, s.path, err)
	}
	cfg, err := parse(raw)
	if err != nil {
		return config.Config{}, fmt.Errorf("last-known-good %s: %w", s.path, err)
	}
	return cfg, nil
}
