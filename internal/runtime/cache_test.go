package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cca2878/crawlbox/internal/config"
)

func fixtureSource(t *testing.T) (config.Source, string) {
	t.Helper()
	wasm := os.Getenv("FIXTURE_WASM")
	if wasm == "" {
		t.Skip("FIXTURE_WASM required")
	}
	b, e := os.ReadFile(wasm)
	if e != nil {
		t.Fatal(e)
	}
	return config.Source{ID: "fixture", Plugin: wasm, SHA256: Sum(b), Config: map[string]any{}, Timeout: time.Minute, MemoryMB: 64, StateBytes: 1 << 20}, Sum(b)
}

// restart forgets compiled plugins held in memory, as a new process would.
func restart(t *testing.T) {
	t.Helper()
	if e := CloseCache(context.Background()); e != nil {
		t.Fatal(e)
	}
}

func cachedFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, wazeroCacheDir(), "*"))
	return files
}

// TestCompilationPersists covers the restart path: the first load compiles
// into the directory wazero itself uses, and a later process reads it back.
func TestCompilationPersists(t *testing.T) {
	s, digest := fixtureSource(t)
	root := t.TempDir()
	if e := SetCacheDir(root); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = SetCacheDir(""); restart(t) })
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(root, digest)
	// Naming the directory differently from wazero would discard every
	// compilation at the next start; this fails if a wazero upgrade renames it.
	if len(cachedFiles(t, dir)) == 0 {
		t.Fatalf("no compilation under %s", filepath.Join(dir, wazeroCacheDir()))
	}
	restart(t)
	if _, warm, e := compilationCache(digest, false); e != nil || !warm {
		t.Fatalf("restart did not find the compilation: warm=%v %v", warm, e)
	}
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatal(e)
	}
}

// TestCompilationCacheHousekeeping covers what is removed: compilations left by
// another wazero version, and plugins no longer configured. Unknown names in
// the cache root are left alone.
func TestCompilationCacheHousekeeping(t *testing.T) {
	s, digest := fixtureSource(t)
	root := t.TempDir()
	if e := SetCacheDir(root); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = SetCacheDir(""); restart(t) })
	stale := filepath.Join(root, digest, "wazero-v0.0.1-"+strings.TrimPrefix(wazeroCacheDir(), "wazero-"))
	other := filepath.Join(root, strings.Repeat("ab", 32))
	unknown := filepath.Join(root, "notes")
	for _, d := range []string{stale, other, unknown} {
		if e := os.MkdirAll(d, 0700); e != nil {
			t.Fatal(e)
		}
	}
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatal(e)
	}
	if e := PruneCache([]string{strings.ToUpper(s.SHA256)}); e != nil {
		t.Fatal(e)
	}
	for path, want := range map[string]bool{stale: false, other: false, unknown: true, filepath.Join(root, digest): true} {
		if _, e := os.Stat(path); (e == nil) != want {
			t.Errorf("%s exists=%v, want %v", path, e == nil, want)
		}
	}
}

// TestDamagedCompilationRecompiles covers a cache entry that no longer reads
// back. It must not fail the load: the entry is discarded and rebuilt.
func TestDamagedCompilationRecompiles(t *testing.T) {
	s, digest := fixtureSource(t)
	root := t.TempDir()
	if e := SetCacheDir(root); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = SetCacheDir(""); restart(t) })
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatal(e)
	}
	files := cachedFiles(t, filepath.Join(root, digest))
	if len(files) == 0 {
		t.Fatal("no compilation written")
	}
	for _, f := range files {
		b, e := os.ReadFile(f)
		if e != nil {
			t.Fatal(e)
		}
		copy(b[len(b)/2:], strings.Repeat("\xff", 64))
		if e = os.WriteFile(f, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	restart(t)
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatalf("damaged cache failed the load: %v", e)
	}
	restart(t)
	if _, _, e := Load(context.Background(), s); e != nil {
		t.Fatalf("rebuilt cache does not load: %v", e)
	}
}
