package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getbarn/barn/internal/gitfixture"
	"github.com/getbarn/barn/internal/testkit"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInitWritesBarnTomlWithoutTheDaemon(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	d.Stop()
	repo := gitfixture.New(t, "init-fresh")

	res := d.MustRunCLI(repo.Dir, "init")

	path := filepath.Join(repo.Dir, "barn.toml")
	assertContains(t, res.Stdout, path)
	// No Recipe matches yet, so the file only explains how to add Processes.
	assertContains(t, readFile(t, path), "[processes.")
}

func TestInitRefusesToOverwriteBarnToml(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	const existing = "# hand-written\n[processes.web]\ncommand = \"serve\"\n"
	repo := gitfixture.New(t, "init-exists").
		WriteFile("barn.toml", existing).
		Commit("add config")

	res := d.RunCLI(repo.Dir, "init")

	if res.ExitCode == 0 {
		t.Fatalf("init overwrote barn.toml:\n%s", res.Output())
	}
	assertContains(t, res.Stderr, "--force")
	if got := readFile(t, filepath.Join(repo.Dir, "barn.toml")); got != existing {
		t.Fatalf("barn.toml changed to:\n%s", got)
	}
}

func TestInitForceRewritesTheResolvedCommittedConfig(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	repo := gitfixture.New(t, "init-force").
		WriteFile("barn.toml", "name = \"init-forced\"\n\n"+
			"[processes.web]\ncommand = '"+server+` --name "web \"quoted\""`+"'\n\n"+
			"[processes.scheduler]\ndisabled = true\n").
		Commit("add config").
		WriteFile("barn.local.toml", "[processes.web]\ncommand = \"personal\"\n")

	d.MustRunCLI(repo.Dir, "init", "--force")

	got := readFile(t, filepath.Join(repo.Dir, "barn.toml"))
	assertContains(t, got, "name = \"init-forced\"")
	// The only Process is the Primary Process, so init says so.
	assertContains(t, got, "[processes.web]\ncommand = ")
	assertContains(t, got, "primary = true")
	assertContains(t, got, "[processes.scheduler]\ndisabled = true\n")
	if strings.Contains(got, `"personal"`) {
		t.Fatalf("init wrote barn.local.toml's settings into barn.toml:\n%s", got)
	}

	// The rewritten file means the same: the committed command, quotes
	// and all, serves the Domain.
	repo.WriteFile("barn.local.toml", "")
	d.MustRunCLI(repo.Dir, "link")
	if res := d.GetServer("https://init-forced.localhost/"); res.Name != `web "quoted"` {
		t.Fatalf("served by %q, want the committed web Process", res.Name)
	}
}

func TestInitReportsInvalidConfigNamingTheFileAndKey(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	const existing = "[processes.web]\nprimary = \"yes\"\n"
	repo := gitfixture.New(t, "init-invalid").
		WriteFile("barn.toml", existing).
		Commit("add config")

	res := d.RunCLI(repo.Dir, "init", "--force")

	if res.ExitCode == 0 {
		t.Fatalf("init succeeded with invalid config:\n%s", res.Output())
	}
	assertContains(t, res.Stderr, "barn.toml")
	assertContains(t, res.Stderr, "processes.web.primary")
	if got := readFile(t, filepath.Join(repo.Dir, "barn.toml")); got != existing {
		t.Fatalf("barn.toml changed to:\n%s", got)
	}
}

func TestInitWritesAtTheWorktreeRootFromASubdirectory(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	repo := gitfixture.New(t, "init-subdir").
		WriteFile("app/Http/.keep", "").
		Commit("add app")

	d.MustRunCLI(filepath.Join(repo.Dir, "app", "Http"), "init")

	readFile(t, filepath.Join(repo.Dir, "barn.toml"))
	if _, err := os.Stat(filepath.Join(repo.Dir, "app", "Http", "barn.toml")); err == nil {
		t.Fatal("init wrote barn.toml in the subdirectory")
	}
}

func TestInitWritesTheIntegrationsProcessesToo(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	// The Recipe and Integration, and the Engines the Recipe names.
	for _, name := range []string{"laravel", "vite", "mysql", "redis", "mailpit"} {
		d.MustRunCLI(d.Home, "plugin", "add", "--yes", testkit.FirstPartyPlugin(t, name))
	}
	d.Stop() // with its Plugins installed, init needs no daemon
	repo := laravelViteRepo(t, "init-vite")

	d.MustRunCLI(repo.Dir, "init")

	written := readFile(t, filepath.Join(repo.Dir, "barn.toml"))
	assertContains(t, written, "[processes.vite]")
	assertContains(t, written, "the laravel Recipe's and the vite Integration's defaults")
}

func TestInitOnAFreshInstallFetchesThePluginsTheProjectNeedsFromTheCatalog(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t) // nothing installed; its Catalog lists the first-party Plugins
	repo := laravelViteRepo(t, "init-fresh")

	res := d.MustRunCLI(repo.Dir, "init")

	assertContains(t, res.Stdout, "Fetched Plugin laravel ")
	assertContains(t, res.Stdout, "Fetched Plugin vite ")
	written := readFile(t, filepath.Join(repo.Dir, "barn.toml"))
	assertContains(t, written, "[processes.vite]")
	assertContains(t, written, "the laravel Recipe's and the vite Integration's defaults")
}

func TestInitWithoutTheDaemonWarnsWhenNoRecipeDetectsTheProject(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	d.Stop()
	repo := laravelViteRepo(t, "init-offline")

	res := d.MustRunCLI(repo.Dir, "init")

	assertContains(t, res.Stderr, "warning: no Recipe detects this Project, and Barn isn't running to fetch one from the Catalog")
}
