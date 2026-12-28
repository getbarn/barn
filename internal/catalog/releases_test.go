package catalog_test

import (
	"strings"
	"testing"

	"github.com/getbarn/barn/internal/catalog"
)

func TestReleasesInRangePreservesAPI1AndSelectsAPI2(t *testing.T) {
	t.Parallel()
	sha := strings.Repeat("a", 64)
	cat := &catalog.Catalog{
		Format: catalog.Format,
		Plugins: []catalog.Plugin{{
			Name: "postgres",
			Releases: []catalog.Release{
				{Version: "1.1.0", APIVersion: 1, URL: "postgres-1.1.0.tar.gz", SHA256: sha, Engines: []string{"postgres"}},
				{Version: "1.2.0", APIVersion: 2, URL: "postgres-1.2.0.tar.gz", SHA256: sha, Engines: []string{"postgres"}},
				{Version: "2.0.0", APIVersion: 3, URL: "postgres-2.0.0.tar.gz", SHA256: sha, Engines: []string{"postgres"}},
			},
		}},
	}
	// Older Barn (API 1 only) keeps seeing 1.1.0 and never sees 1.2.0.
	if v1 := cat.Releases("postgres", 1); len(v1) != 1 || v1[0].Version != "1.1.0" {
		t.Fatalf("API 1 Releases = %+v, want [1.1.0]", v1)
	}
	// Barn v0.4.0 (API 1..2) picks 1.2.0 first, still falls back to 1.1.0, and ignores API 3.
	v12 := cat.ReleasesInRange("postgres", 1, 2)
	if len(v12) != 2 || v12[0].Version != "1.2.0" || v12[1].Version != "1.1.0" {
		t.Fatalf("API 1..2 ReleasesInRange = %+v, want [1.2.0, 1.1.0]", v12)
	}
}
