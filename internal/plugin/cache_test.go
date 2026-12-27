package plugin

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveDirCachesAndInvalidatesOnRapidSameSizeRewrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	globalCfg := filepath.Join(t.TempDir(), "config.toml")
	h, err := Open(Options{Dir: filepath.Join(t.TempDir(), "plugins"), GlobalConfig: globalCfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })

	tomlFile := filepath.Join(dir, "barn.toml")
	if err := os.WriteFile(tomlFile, []byte("name = \"alpha\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := h.ResolveDir(dir)
	if err != nil || res.Name != "alpha" {
		t.Fatalf("first ResolveDir = %q, %v; want alpha", res.Name, err)
	}

	// Overwrite immediately with identical byte length (racy filesystem mtime).
	if err := os.WriteFile(tomlFile, []byte("name = \"bravo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = h.ResolveDir(dir)
	if err != nil || res.Name != "bravo" {
		t.Fatalf("ResolveDir after rapid same-size rewrite = %q, %v; want bravo", res.Name, err)
	}

	// Creating barn.local.toml must invalidate the cached entry too.
	localFile := filepath.Join(dir, "barn.local.toml")
	if err := os.WriteFile(localFile, []byte("name = \"local\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = h.ResolveDir(dir)
	if err != nil || res.Name != "local" {
		t.Fatalf("ResolveDir after adding barn.local.toml = %q, %v; want local", res.Name, err)
	}
}

func BenchmarkResolveDirCached(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "barn.toml"), []byte("name = \"shop\"\n[processes.web]\ncommand = \"echo hi\"\nprimary = true\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	h, err := Open(Options{Dir: filepath.Join(b.TempDir(), "plugins")})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { h.Close() })
	if _, err := h.ResolveDir(dir); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := h.ResolveDir(dir); err != nil {
			b.Fatal(err)
		}
	}
}
