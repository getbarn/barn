package e2e

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/testkit/pgwire"
)

// TestPostgresDatabasesOnARealContainerEngine is the slow tier for Postgres:
// the default version (18, whose image keeps its data elsewhere) and an
// older pinned one, against a real server (SCRAM logins, a real CREATE
// DATABASE … TEMPLATE refusing a template in use).
func TestPostgresDatabasesOnARealContainerEngine(t *testing.T) {
	for name, engine := range realEngines(t) {
		for _, version := range []struct{ version, services string }{{"18", ""}, {"16", "[services]\npostgres = \"16\"\n"}} {
			t.Run(name+"/"+version.version, func(t *testing.T) {
				t.Parallel()
				d, prefix := realEngineDaemon(t, engine)
				containerName := prefix + "-postgres-" + version.version
				removeContainer(t, engine, containerName)
				// `worktree ready` must not wait for a download.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				if err := engine.Pull(ctx, "docker.io/library/postgres:"+version.version); err != nil {
					t.Fatalf("pulling postgres:%s: %v", version.version, err)
				}
				port := 5432
				if version.version != "18" {
					port = 54316
				}
				project := "pg-real-" + name + "-" + version.version
				db := "pg_real_" + name + "_" + version.version
				repo := postgresProject(t, project, version.services)

				d.MustRunCLI(repo.Dir, "link", "--yes")
				d.MustRunCLI(repo.Dir, "worktree", "ready")
				// TCP authentication must enforce passwords (never trust).
				if bad, err := pgwire.Connect(context.Background(), pgwire.Config{
					Addr:     net.JoinHostPort(d.ServiceHost(), strconv.Itoa(port)),
					User:     pinnedPluginUser,
					Password: "wrong-password",
					Database: db,
				}); err == nil {
					bad.Close()
					t.Fatal("Postgres accepted a wrong TCP password")
				}
				worker := dialPostgres(t, d, port, db)
				pgExec(t, worker, "CREATE TABLE notes (body text)")
				pgExec(t, worker, "INSERT INTO notes VALUES ('main-data')")

				wt := repo.AddWorktree("feature")
				d.MustRunCLI(wt.Dir, "worktree", "ready")

				copied := dialPostgres(t, d, port, db+"__feature")
				if got := pgColumn(t, copied, "SELECT body FROM notes"); !slices.Equal(got, []string{"main-data"}) {
					t.Fatalf("the Worktree's database has notes %q, want the main Worktree's", got)
				}
				if err := worker.Exec(context.Background(), "SELECT body FROM notes"); !pgwire.HasCode(err, pgwire.AdminShutdown) {
					t.Fatalf("the open connection answered %v, want it closed by the copy (SQLSTATE 57P01)", err)
				}
				copied.Close()

				// The data is in Barn's volume: it survives the container
				// stopping.
				d.MustRunCLI(d.Home, "services", "down", "postgres:"+version.version)
				again := dialPostgres(t, d, port, db)
				if got := pgColumn(t, again, "SELECT body FROM notes"); !slices.Equal(got, []string{"main-data"}) {
					t.Fatalf("after a restart the main Worktree's database has notes %q", got)
				}
			})
		}
	}
}

// TestTestDatabasesOnARealContainerEngine is the slow tier for Test
// Databases: on a real Postgres server, each Worktree's Test Database is
// created empty (never cloned, even with the main Worktree's Test Database
// in use) and .env.testing points at it.
func TestTestDatabasesOnARealContainerEngine(t *testing.T) {
	for name, engine := range realEngines(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, prefix := realEngineDaemon(t, engine)
			removeContainer(t, engine, prefix+"-postgres-18")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if err := engine.Pull(ctx, "docker.io/library/postgres:18"); err != nil {
				t.Fatalf("pulling postgres:18: %v", err)
			}
			db := "tdb_real_" + name
			repo := postgresProject(t, "tdb-real-"+name, `test = "on"`).
				WriteFile(".env.testing", "APP_ENV=testing\n")

			d.MustRunCLI(repo.Dir, "link", "--yes")
			d.MustRunCLI(repo.Dir, "worktree", "ready")
			assertEmptyPostgresDatabase(t, d, 5432, db+"_test")
			// A test run in the main Worktree, still connected.
			tests := dialPostgres(t, d, 5432, db+"_test")
			pgExec(t, tests, "CREATE TABLE notes (body text)")

			wt := repo.AddWorktree("feature")
			d.MustRunCLI(wt.Dir, "worktree", "ready")

			assertEmptyPostgresDatabase(t, d, 5432, db+"__feature_test")
			assertContains(t, readFile(t, filepath.Join(wt.Dir, ".env.testing")), "DB_DATABASE="+db+"__feature_test\n")
			if got := pgColumn(t, tests, "SELECT tablename FROM pg_tables WHERE schemaname = 'public'"); !slices.Equal(got, []string{"notes"}) {
				t.Fatalf("the main Worktree's Test Database has tables %v after a Worktree was added, want notes", got)
			}
		})
	}
}

// TestPostgresUpgradeFromLegacyVolumeEnforcesTCPPasswordOnARealContainerEngine
// initializes a real Postgres 18 volume with the legacy v1 (bridge, default
// initdb localhost trust) setup, writes data, then upgrades it in place to the
// current host-network Engine manifest and verifies both data survival and
// that wrong TCP passwords over 127.0.0.1 are rejected.
func TestPostgresUpgradeFromLegacyVolumeEnforcesTCPPasswordOnARealContainerEngine(t *testing.T) {
	for name, eng := range realEngines(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, prefix := realEngineDaemon(t, eng)
			containerName := prefix + "-postgres-18"
			removeContainer(t, eng, containerName)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if err := eng.Pull(ctx, "docker.io/library/postgres:18"); err != nil {
				t.Fatalf("pulling postgres:18: %v", err)
			}
			// Step 1: Initialize the volume using legacy v1 bridge spec (no
			// POSTGRES_INITDB_ARGS, so initdb writes 127.0.0.1/32 trust).
			legacySpec := container.Spec{
				Name:         containerName,
				Image:        "docker.io/library/postgres:18",
				Labels:       map[string]string{"dev.getbarn.service": "postgres:18"},
				Port:         5432,
				Volume:       containerName,
				VolumeTarget: "/var/lib/postgresql/data",
				Env: []string{
					"PGDATA=/var/lib/postgresql/data",
					"POSTGRES_PASSWORD=barn",
					"POSTGRES_USER=barn",
				},
			}
			legacyAddr, err := eng.Start(ctx, legacySpec)
			if err != nil {
				t.Fatalf("starting legacy postgres container: %v", err)
			}
			// Wait for the real TCP-listening server (not the temporary
			// Unix-socket-only initdb server).
			deadline := time.Now().Add(60 * time.Second)
			for {
				conn, err := pgwire.Connect(ctx, pgwire.Config{
					Addr:     legacyAddr,
					User:     pinnedPluginUser,
					Password: "barn",
					Database: "postgres",
				})
				if err == nil {
					conn.Close()
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("legacy postgres did not accept TCP: %v", err)
				}
				time.Sleep(200 * time.Millisecond)
			}
			// Create a legacy database and row in the volume.
			db := "pg_upgrade_" + name
			if out, err := eng.Exec(ctx, containerName, []string{"psql", "-U", "barn", "-d", "postgres", "-c", `CREATE DATABASE "` + db + `"`}); err != nil || out.ExitCode != 0 {
				t.Fatalf("creating legacy db: %v (%s)", err, out.Stderr)
			}
			if out, err := eng.Exec(ctx, containerName, []string{"psql", "-U", "barn", "-d", db, "-c", "CREATE TABLE legacy (v text); INSERT INTO legacy VALUES ('survived')"}); err != nil || out.ExitCode != 0 {
				t.Fatalf("seeding legacy db: %v (%s)", err, out.Stderr)
			}
			if err := eng.Stop(ctx, containerName); err != nil {
				t.Fatalf("stopping legacy container: %v", err)
			}

			// Step 2: Link a Project using the updated host-network postgres
			// Engine on the exact same volume/container name.
			repo := postgresProject(t, "pg-upgrade-"+name, "")
			d.MustRunCLI(repo.Dir, "link", "--yes")
			d.MustRunCLI(repo.Dir, "worktree", "ready")

			// Wrong TCP password over 127.0.0.1 MUST be rejected even on the
			// upgraded legacy volume.
			if bad, err := pgwire.Connect(context.Background(), pgwire.Config{
				Addr:     net.JoinHostPort(d.ServiceHost(), "5432"),
				User:     pinnedPluginUser,
				Password: "wrong-password",
				Database: db,
			}); err == nil {
				bad.Close()
				t.Fatal("upgraded Postgres volume accepted a wrong TCP password")
			}
			// Correct password succeeds and legacy data survived.
			conn := dialPostgres(t, d, 5432, db)
			if got := pgColumn(t, conn, "SELECT v FROM legacy"); !slices.Equal(got, []string{"survived"}) {
				t.Fatalf("upgraded legacy rows = %q, want [survived]", got)
			}
		})
	}
}
