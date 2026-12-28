package plugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getbarn/barn/internal/plugin"
)

func TestAPI1EngineCannotUseAPI2Features(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	engineTOML := `
name = "pg"
default_version = "18"
image = "docker.io/library/postgres"
port = 5432
host_network = true
data_dir = "/var/lib/postgresql/data"
[[ready]]
kind = "postgres"
`
	if err := os.WriteFile(filepath.Join(dir, "pg.toml"), []byte(engineTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	// api_version: 1 must be rejected so authors cannot break older Barns.
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{
		"name": "pg",
		"version": "1.2.0",
		"api_version": 1,
		"engines": ["pg.toml"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := plugin.Open(plugin.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if _, err := h.Inspect(dir); err == nil || !strings.Contains(err.Error(), "api_version to 2") {
		t.Fatalf("Inspect API 1 host_network engine = %v, want api_version 2 error", err)
	}

	// api_version: 2 must succeed.
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{
		"name": "pg",
		"version": "1.2.0",
		"api_version": 2,
		"engines": ["pg.toml"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := h.Inspect(dir)
	if err != nil {
		t.Fatalf("Inspect API 2 host_network engine: %v", err)
	}
	if len(p.Engines) != 1 || !p.Engines[0].HostNetwork {
		t.Fatalf("parsed engines = %+v, want HostNetwork=true", p.Engines)
	}

	// Explicit host_network = false must still require api_version: 2 because
	// Barn API 1 rejects the unknown TOML key.
	falseDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(falseDir, "kv.toml"), []byte(`
name = "kv"
default_version = "1"
image = "docker.io/library/redis"
port = 6379
host_network = false
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(falseDir, "plugin.json"), []byte(`{
		"name": "kv",
		"version": "1.2.0",
		"api_version": 1,
		"engines": ["kv.toml"]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Inspect(falseDir); err == nil || !strings.Contains(err.Error(), "api_version to 2") {
		t.Fatalf("Inspect API 1 host_network=false = %v, want api_version 2 error", err)
	}
}
