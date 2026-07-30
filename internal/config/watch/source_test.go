package watch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
)

// TestFileSourceSeparatesUnreachableFromInvalid is the classification the whole
// package rests on. Unreachable takes 04 §9.2's rung and is expected to clear
// itself; invalid needs a human. Collapsing them means either paging someone for a
// network blip or riding out a broken policy under a metric nobody escalates.
func TestFileSourceSeparatesUnreachableFromInvalid(t *testing.T) {
	dir := t.TempDir()

	missing := NewFileSource(filepath.Join(dir, "absent.yaml"))
	_, err := missing.Fetch(context.Background())
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("a missing file gave %v, want ErrUnavailable", err)
	}

	for name, body := range map[string][]byte{
		"unparseable": []byte("models: {\n  broken"),
		"dangling provider reference": []byte(`version: 1
providers: {}
models:
  chat:
    candidates:
      - provider: nope
        model: m
`),
		"no models at all": []byte("version: 1\n"),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "cfg-"+name+".yaml")
			writeFile(t, path, body)

			_, err := NewFileSource(path).Fetch(context.Background())
			if err == nil {
				t.Fatal("Fetch accepted an invalid config")
			}
			if errors.Is(err, ErrUnavailable) {
				t.Error("a readable-but-invalid config was classified as an unreachable source")
			}
		})
	}
}

func TestFileSourceReportsUnchanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(1, "v1"))

	src := NewFileSource(path)
	if _, err := src.Fetch(context.Background()); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	for i := range 3 {
		if _, err := src.Fetch(context.Background()); !errors.Is(err, ErrUnchanged) {
			t.Fatalf("Fetch %d gave %v, want ErrUnchanged", i+2, err)
		}
	}

	writeFile(t, path, validYAML(2, "v2"))
	cfg, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch after change: %v", err)
	}
	if cfg.Version != 2 {
		t.Errorf("version=%d, want 2", cfg.Version)
	}
}

// TestFileSourceDetectsASameLengthEdit is why change detection is a digest and not
// mtime+size. A same-length edit within the filesystem's mtime granularity is
// exactly what a test produces and what an operator eventually does by hand.
func TestFileSourceDetectsASameLengthEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")

	first := validYAML(1, "aaa")
	second := validYAML(1, "bbb")
	if len(first) != len(second) {
		t.Fatalf("test premise broken: %d != %d bytes", len(first), len(second))
	}

	src := NewFileSource(path)
	writeFile(t, path, first)
	if _, err := src.Fetch(context.Background()); err != nil {
		t.Fatalf("first Fetch: %v", err)
	}

	writeFile(t, path, second)
	cfg, err := src.Fetch(context.Background())
	if err != nil {
		t.Fatalf("same-length edit was missed: %v", err)
	}
	if got := cfg.Models["chat-default"].Description; got != "bbb" {
		t.Errorf("description=%q, want bbb", got)
	}
}

// TestInvalidBytesKeepBeingReported: recording the digest of bytes that failed to
// parse would report an operator's broken policy exactly once and then go quiet,
// which reads like the problem resolved itself.
func TestInvalidBytesKeepBeingReported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, []byte(invalidYAML))

	src := NewFileSource(path)
	for i := range 3 {
		if _, err := src.Fetch(context.Background()); err == nil {
			t.Fatalf("Fetch %d accepted the invalid config", i+1)
		} else if errors.Is(err, ErrUnchanged) {
			t.Fatalf("Fetch %d went quiet on a still-broken config", i+1)
		}
	}

	writeFile(t, path, validYAML(1, "fixed"))
	if _, err := src.Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch after the fix: %v", err)
	}
}

func TestFileSourceDescribesItself(t *testing.T) {
	if got := NewFileSource("/etc/gateway.yaml").Describe(); got != "file:/etc/gateway.yaml" {
		t.Errorf("Describe = %q", got)
	}
}

// TestFileSourceLayersOverDefaults pins the duplication of config.Load's layering.
// If Load's body changes and this does not, a field an operator left out of the
// file would come back as a zero value here and as a default there.
func TestFileSourceLayersOverDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(1, "v1"))

	viaSource, err := NewFileSource(path).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	viaLoad, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if viaSource.Server != viaLoad.Server {
		t.Errorf("server settings diverge:\n source=%+v\n load  =%+v", viaSource.Server, viaLoad.Server)
	}
	if viaSource.Cache.DefaultTTL != viaLoad.Cache.DefaultTTL || viaSource.Cache.Enabled != viaLoad.Cache.Enabled {
		t.Errorf("cache defaults diverge: source=%+v load=%+v", viaSource.Cache, viaLoad.Cache)
	}
	if viaSource.Telemetry != viaLoad.Telemetry {
		t.Errorf("telemetry defaults diverge:\n source=%+v\n load  =%+v", viaSource.Telemetry, viaLoad.Telemetry)
	}
}

// TestLKGRoundTripsEveryField guards the persistence format. The snapshot is
// written by marshalling the live Config, so a field that does not survive
// marshal/unmarshal would come back as a zero value on the one path where nobody
// is watching — a cold start during an outage.
func TestLKGRoundTripsEveryField(t *testing.T) {
	dir := t.TempDir()
	store := lkgStore{path: filepath.Join(dir, "nested", "lkg.yaml")}

	want := goodConfig(11)
	want.Server.Addr = ":9999"
	want.Cache.ReadOnlyTools = []string{"search"}
	want.Telemetry.TraceSampleRatio = 0.25
	want.Auth.Keys = []config.Key{{
		KeyID: "k1", KeyHash: "abc", Team: "t", Product: "p", Environment: "dev",
	}}

	if err := store.write(want); err != nil {
		t.Fatalf("write: %v", err)
	}

	info, err := os.Stat(store.path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mode=%v, want 0600", perm)
	}

	got, err := store.read()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Version != want.Version || got.Server != want.Server || got.Telemetry != want.Telemetry {
		t.Errorf("round trip lost fields:\n got=%+v\nwant=%+v", got, want)
	}
	if len(got.Auth.Keys) != 1 || got.Auth.Keys[0].KeyHash != "abc" {
		t.Errorf("auth keys lost: %+v", got.Auth.Keys)
	}
	if len(got.Models) != 1 || len(got.Models["chat-default"].Candidates) != 1 {
		t.Errorf("models lost: %+v", got.Models)
	}
}

func TestLKGWriteIsAtomicAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	store := lkgStore{path: filepath.Join(dir, "lkg.yaml")}

	for v := range int64(5) {
		if err := store.write(goodConfig(v + 1)); err != nil {
			t.Fatalf("write %d: %v", v, err)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "lkg.yaml" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory holds %v, want only lkg.yaml: a stale temp file is a half-written snapshot waiting to be trusted", names)
	}
}

func TestLKGWithNoPathIsANoOp(t *testing.T) {
	store := lkgStore{}
	if err := store.write(goodConfig(1)); err != nil {
		t.Errorf("write with no path: %v", err)
	}
	if _, err := store.read(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("read with no path gave %v, want ErrUnavailable", err)
	}
}
