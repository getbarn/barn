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

func TestRuntimeDoesNotCacheTransientExecutionErrors(t *testing.T) {
	t.Parallel()
	rt, err := newRuntime(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()

	dir := t.TempDir()
	// Calling with a missing WASM module fails; the error must NOT be cached
	// in rt.results (otherwise restoring the module would keep returning the
	// cached failure permanently).
	missing := Plugin{
		Manifest: Manifest{Name: "broken", Version: "1.0.0", APIVersion: 1},
		Dir:      t.TempDir(),
		SHA256:   "abc",
	}
	if _, _, err := rt.callTracked(missing, request{Call: "recipe", Name: "broken"}, dir); err == nil {
		t.Fatal("callTracked on missing module succeeded unexpectedly")
	}
	rt.mu.Lock()
	cachedCount := len(rt.results["broken"])
	rt.mu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("rt.results cached %d failed execution(s), want 0", cachedCount)
	}
}

func TestCacheableOutputRejectsSDKErrorsAndInvalidJSON(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{name: "valid recipe response", out: `{"layer":{}}`, want: true},
		{name: "empty error string", out: `{"error":"","layer":{}}`, want: true},
		{name: "null error", out: `{"error":null}`, want: true},
		{name: "sdk string error", out: `{"error":"broken"}`, want: false},
		{name: "sdk object error", out: `{"error":{"message":"broken"}}`, want: false},
		{name: "invalid json", out: `not-json`, want: false},
		{name: "empty stdout", out: ``, want: false},
	}
	for _, tc := range cases {
		if got := cacheableOutput([]byte(tc.out)); got != tc.want {
			t.Errorf("%s: cacheableOutput(%q) = %v, want %v", tc.name, tc.out, got, tc.want)
		}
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
