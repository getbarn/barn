package e2e

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/engine"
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
// initializes real Postgres 18 (SCRAM) and Postgres 13 (MD5) volumes with the
// legacy v1 (bridge, default initdb localhost trust for all and replication)
// setup, writes data, then upgrades each in place to the current host-network
// Engine manifest and verifies:
//   - data survives across the upgrade,
//   - wrong TCP passwords are rejected for both SQL and physical replication,
//   - correct TCP passwords succeed for both SQL and physical replication
//     (including MD5 verifiers on Postgres 13), and
//   - pg_hba.conf is not rewritten on subsequent steady-state restarts.
func TestPostgresUpgradeFromLegacyVolumeEnforcesTCPPasswordOnARealContainerEngine(t *testing.T) {
	for name, eng := range realEngines(t) {
		for _, tc := range []struct {
			version  string
			services string
			port     int
		}{
			{version: "18", services: "", port: 5432},
			{version: "13", services: "[services]\npostgres = \"13\"\n", port: 54313},
		} {
			t.Run(name+"/"+tc.version, func(t *testing.T) {
				t.Parallel()
				d, prefix := realEngineDaemon(t, eng)
				containerName := prefix + "-postgres-" + tc.version
				removeContainer(t, eng, containerName)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				image := "docker.io/library/postgres:" + tc.version
				if err := eng.Pull(ctx, image); err != nil {
					t.Fatalf("pulling %s: %v", image, err)
				}
				// Step 1: Initialize the volume using legacy v1 bridge spec (no
				// POSTGRES_INITDB_ARGS, so initdb writes 127.0.0.1/32 trust for
				// both all and replication).
				legacySpec := container.Spec{
					Name:         containerName,
					Image:        image,
					Labels:       map[string]string{"dev.getbarn.service": "postgres:" + tc.version},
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
					t.Fatalf("starting legacy postgres:%s container: %v", tc.version, err)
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
						t.Fatalf("legacy postgres:%s did not accept TCP: %v", tc.version, err)
					}
					time.Sleep(200 * time.Millisecond)
				}
				// Create a legacy database and row in the volume.
				db := "pg_upgrade_" + name + "_" + tc.version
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
				repo := postgresProject(t, "pg-upgrade-"+name+"-"+tc.version, tc.services)
				d.MustRunCLI(repo.Dir, "link", "--yes")
				d.MustRunCLI(repo.Dir, "worktree", "ready")

				// Verify whether the installed postgres plugin enables host
				// networking; when it does, positively verify both host-network
				// port assignment and pg_hba.conf migration (all + replication,
				// version-appropriate method, preserving local Unix socket trust).
				manifestPath := filepath.Join(d.Paths.Plugins(), "postgres", "postgres.toml")
				manifestData, err := os.ReadFile(manifestPath)
				if err != nil {
					t.Fatalf("reading installed postgres manifest: %v", err)
				}
				manifest, err := engine.Parse(manifestPath, manifestData)
				if err != nil {
					t.Fatalf("parsing installed postgres manifest: %v", err)
				}
				if manifest.HostNetwork {
					if supported, err := eng.SupportsHostNetwork(ctx); err == nil && supported {
						pubAddr, running, err := eng.Running(ctx, containerName, 5432)
						if err != nil || !running {
							t.Fatalf("inspecting upgraded container: addr=%q running=%v err=%v", pubAddr, running, err)
						}
						pubHost, pubPortStr, err := net.SplitHostPort(pubAddr)
						pubPort, perr := strconv.Atoi(pubPortStr)
						if err != nil || perr != nil || pubHost != d.ServiceHost() || pubPort < 15000 || pubPort > 19999 {
							t.Fatalf("upgraded postgres:%s published at %q, expected host-network %s:[15000..19999]", tc.version, pubAddr, d.ServiceHost())
						}
					}
					hbaOut, err := eng.Exec(ctx, containerName, []string{"cat", "/var/lib/postgresql/data/pg_hba.conf"})
					if err != nil || hbaOut.ExitCode != 0 {
						t.Fatalf("reading upgraded pg_hba.conf: %v (%s)", err, hbaOut.Stderr)
					}
					hba := string(hbaOut.Stdout)
					unmigrated := regexp.MustCompile(`(?m)^\s*host\s+(all|replication)\s+all\s+(127\.0\.0\.1/32|::1/128)\s+trust(\s*(#.*)?)?$`)
					if m := unmigrated.FindString(hba); m != "" {
						t.Fatalf("upgraded postgres:%s pg_hba.conf still contains loopback trust rule: %q", tc.version, m)
					}
					wantMethod := "scram-sha-256"
					if tc.version == "13" {
						wantMethod = "md5"
					}
					for _, dbCol := range []string{"all", "replication"} {
						wantRe := regexp.MustCompile(`(?m)^\s*host\s+` + dbCol + `\s+all\s+127\.0\.0\.1/32\s+` + regexp.QuoteMeta(wantMethod) + `\b`)
						if !wantRe.MatchString(hba) {
							t.Fatalf("upgraded postgres:%s pg_hba.conf missing migrated 127.0.0.1/32 %s %s rule:\n%s", tc.version, dbCol, wantMethod, hba)
						}
					}
					if !strings.Contains(hba, "local") || !regexp.MustCompile(`(?m)^\s*local\s+all\s+all\s+trust\b`).MatchString(hba) {
						t.Fatalf("upgraded postgres:%s pg_hba.conf lost local Unix-socket trust rule:\n%s", tc.version, hba)
					}
				}

				addr := net.JoinHostPort(d.ServiceHost(), strconv.Itoa(tc.port))
				// Wrong TCP password over 127.0.0.1 MUST be rejected for SQL
				// AND physical replication even on upgraded legacy volumes.
				if bad, err := pgwire.Connect(context.Background(), pgwire.Config{
					Addr:     addr,
					User:     pinnedPluginUser,
					Password: "wrong-password",
					Database: db,
				}); err == nil {
					bad.Close()
					t.Fatalf("upgraded Postgres %s volume accepted a wrong SQL TCP password", tc.version)
				}
				if badRep, err := pgwire.Connect(context.Background(), pgwire.Config{
					Addr:        addr,
					User:        pinnedPluginUser,
					Password:    "wrong-password",
					Database:    "postgres",
					Replication: "true",
				}); err == nil {
					badRep.Close()
					t.Fatalf("upgraded Postgres %s volume accepted a wrong physical replication TCP password", tc.version)
				}
				// Correct password succeeds for SQL and physical replication,
				// and legacy data survived.
				conn := dialPostgres(t, d, tc.port, db)
				if got := pgColumn(t, conn, "SELECT v FROM legacy"); !slices.Equal(got, []string{"survived"}) {
					t.Fatalf("upgraded legacy rows = %q, want [survived]", got)
				}
				conn.Close()
				repConn, err := pgwire.Connect(context.Background(), pgwire.Config{
					Addr:        addr,
					User:        pinnedPluginUser,
					Password:    "barn",
					Database:    "postgres",
					Replication: "true",
				})
				if err != nil {
					t.Fatalf("upgraded Postgres %s rejected correct physical replication password: %v", tc.version, err)
				}
				repConn.Close()

				// Record pg_hba.conf inode + mtime and verify a steady-state
				// restart does not rewrite pg_hba.conf again.
				statBefore, err := eng.Exec(ctx, containerName, []string{"stat", "-c", "%i %Y %a", "/var/lib/postgresql/data/pg_hba.conf"})
				if err != nil || statBefore.ExitCode != 0 {
					t.Fatalf("stat pg_hba.conf before restart: %v (%s)", err, statBefore.Stderr)
				}
				d.MustRunCLI(d.Home, "services", "down", "postgres:"+tc.version)
				again := dialPostgres(t, d, tc.port, db)
				again.Close()
				statAfter, err := eng.Exec(ctx, containerName, []string{"stat", "-c", "%i %Y %a", "/var/lib/postgresql/data/pg_hba.conf"})
				if err != nil || statAfter.ExitCode != 0 {
					t.Fatalf("stat pg_hba.conf after restart: %v (%s)", err, statAfter.Stderr)
				}
				if string(statBefore.Stdout) != string(statAfter.Stdout) {
					t.Fatalf("pg_hba.conf was rewritten on steady-state restart: before=%q after=%q", statBefore.Stdout, statAfter.Stdout)
				}
			})
		}
	}
}
