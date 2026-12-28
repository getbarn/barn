package service_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/service"
)

type countingEngine struct {
	*containertest.Fake
	runningCalls atomic.Int64
	startCalls   atomic.Int64
	execCalls    atomic.Int64
}

func (e *countingEngine) Running(ctx context.Context, name string, port int) (string, bool, error) {
	e.runningCalls.Add(1)
	return e.Fake.Running(ctx, name, port)
}

func (e *countingEngine) Start(ctx context.Context, spec container.Spec) (string, error) {
	e.startCalls.Add(1)
	return e.Fake.Start(ctx, spec)
}

func (e *countingEngine) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	e.execCalls.Add(1)
	return e.Fake.Exec(ctx, name, cmd)
}

func freeTestPort(t testing.TB) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func redisManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func mailpitManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("mailpit.toml", []byte(`
name = "mailpit"
default_version = "1"
image = "docker.io/axllent/mailpit"
port = 1025
web_port = 8025
data_dir = "/data"
[[ready]]
kind = "banner"
expect = "220"
[[ready]]
kind = "http"
port = 8025
path = "/"
status = 200
[[domains]]
label = "mail"
port = 8025
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func postgresManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("postgres.toml", []byte(`
name = "postgres"
default_version = "18"
image = "docker.io/library/postgres"
port = 5432
data_dir = "/var/lib/postgresql/data"
user = "barn"
[[ready]]
kind = "command"
command = ["pg_isready", "-U", "{user}"]
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSteadyStateConnectionsAvoidContainerInspectAndRecoverAfterKill(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-fast",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: redisManifest(t), Version: "7", Port: port})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	ping := func() {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("dial %s: %v", addr, err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(conn, "*1\r\n$4\r\nPING\r\n")
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || line != "+PONG\r\n" {
			t.Fatalf("PING = %q, %v", line, err)
		}
	}

	// Warm start.
	ping()
	beforeRunning := eng.runningCalls.Load()

	// 25 concurrent connections must make zero Engine.Running inspect calls.
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(ping)
	}
	wg.Wait()
	if got := eng.runningCalls.Load() - beforeRunning; got != 0 {
		t.Fatalf("steady-state connections made %d Engine.Running calls, want 0", got)
	}

	// Killing the container behind Barn's back recovers on the next connection.
	eng.Kill("test-fast-redis-7")
	ping()
	if got := eng.startCalls.Load(); got != 2 {
		t.Fatalf("start calls = %d after kill, want 2", got)
	}
}

func TestForwardCachesPublishedPorts(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-fwd",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: mailpitManifest(t), Version: "1", Port: port})

	ctx := context.Background()
	first, err := mgr.Forward(ctx, "mailpit:1", 8025)
	if err != nil || first == "" {
		t.Fatalf("first Forward: %q, %v", first, err)
	}
	before := eng.runningCalls.Load()

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			got, err := mgr.Forward(ctx, "mailpit:1", 8025)
			if err != nil || got != first {
				t.Errorf("Forward = %q, %v; want %q", got, err, first)
			}
		})
	}
	wg.Wait()

	if got := eng.runningCalls.Load() - before; got != 0 {
		t.Fatalf("50 cached Forward calls made %d Engine.Running calls, want 0", got)
	}
}

func TestExecSkipsInspectWhenRunningAndRecoversAfterKill(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-exec",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: postgresManifest(t), Version: "18", Port: port})

	ctx := context.Background()
	cmd := []string{"pg_isready", "-U", "barn"}
	if out, err := mgr.Exec(ctx, "postgres:18", cmd); err != nil || out.ExitCode != 0 {
		t.Fatalf("first Exec: %+v, %v", out, err)
	}
	before := eng.runningCalls.Load()

	for range 10 {
		if out, err := mgr.Exec(ctx, "postgres:18", cmd); err != nil || out.ExitCode != 0 {
			t.Fatalf("Exec: %+v, %v", out, err)
		}
	}
	if got := eng.runningCalls.Load() - before; got != 0 {
		t.Fatalf("10 Exec calls while running made %d Engine.Running calls, want 0", got)
	}

	eng.Kill("test-exec-postgres-18")
	if out, err := mgr.Exec(ctx, "postgres:18", cmd); err != nil || out.ExitCode != 0 {
		t.Fatalf("Exec after kill: %+v, %v", out, err)
	}
	if got := eng.startCalls.Load(); got != 2 {
		t.Fatalf("start calls = %d after kill, want 2", got)
	}
}

func TestLookupByEnginePrefersDefaultElseFirstSorted(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-lookup",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	m := redisManifest(t)
	mgr.Serve(service.Service{Engine: m, Version: "6.2", Port: freeTestPort(t)})
	mgr.Serve(service.Service{Engine: m, Version: "6.0", Port: freeTestPort(t)})

	if got, ok := mgr.LookupByEngine("redis", "7"); !ok || got != "redis:6.0" {
		t.Fatalf("LookupByEngine without default = %q, %v; want redis:6.0", got, ok)
	}
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: freeTestPort(t)})
	if got, ok := mgr.LookupByEngine("redis", "7"); !ok || got != "redis:7" {
		t.Fatalf("LookupByEngine with default = %q, %v; want redis:7", got, ok)
	}
}

func BenchmarkForwardCached(b *testing.B) {
	eng := &countingEngine{Fake: containertest.New()}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: fmt.Sprintf("bench-fwd-%d", time.Now().UnixNano()),
	})
	b.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: mailpitManifest(b), Version: "1", Port: freeTestPort(b)})
	ctx := context.Background()
	if _, err := mgr.Forward(ctx, "mailpit:1", 8025); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := mgr.Forward(ctx, "mailpit:1", 8025); err != nil {
				b.Error(err)
			}
		}
	})
}

func hostNetworkRedisManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
command = ["redis-server", "--bind", "{host}", "--port", "{port}"]
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func wireProbePostgresManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("postgres.toml", []byte(`
name = "postgres"
default_version = "18"
image = "docker.io/library/postgres"
port = 5432
host_network = true
data_dir = "/var/lib/postgresql/data"
user = "barn"
command = ["postgres", "-c", "listen_addresses={host}", "-p", "{port}"]
[[ready]]
kind = "postgres"
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func wireProbeMySQLManifest(t testing.TB) *engine.Manifest {
	t.Helper()
	m, err := engine.Parse("mysql.toml", []byte(`
name = "mysql"
default_version = "8.4"
image = "docker.io/library/mysql"
port = 3306
host_network = true
data_dir = "/var/lib/mysql"
user = "barn"
command = ["mysqld", "--bind-address={host}", "--port={port}"]
[[ready]]
kind = "mysql"
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestHostNetworkProxyAndDirectModeAndNativeWireProbes(t *testing.T) {
	t.Parallel()

	// 1. Native postgres & mysql wire probes succeed with zero container Exec calls.
	t.Run("native wire probes", func(t *testing.T) {
		t.Parallel()
		eng := &countingEngine{Fake: containertest.New()}
		mgr := service.New(service.Options{
			Engine: eng,
			Clock:  clock.Real(),
			Hosts:  []string{"127.0.0.1"},
			Prefix: "test-wire",
		})
		t.Cleanup(func() { mgr.Close(context.Background()) })

		mgr.Serve(service.Service{Engine: wireProbePostgresManifest(t), Version: "18", Port: freeTestPort(t)})
		mgr.Serve(service.Service{Engine: wireProbeMySQLManifest(t), Version: "8.4", Port: freeTestPort(t)})

		if err := mgr.Up(context.Background(), "postgres:18"); err != nil {
			t.Fatalf("postgres Up: %v", err)
		}
		if err := mgr.Up(context.Background(), "mysql:8.4"); err != nil {
			t.Fatalf("mysql Up: %v", err)
		}
		if got := eng.execCalls.Load(); got != 0 {
			t.Fatalf("wire probes made %d Exec calls, want 0", got)
		}
	})

	// 2. Direct mode (Proxy=false): wake-up listener hands off Service.Port to
	// container, subsequent connections go directly to container, and Down
	// re-binds the wake-up listener so lazy wake still works.
	t.Run("direct mode handoff and rebind", func(t *testing.T) {
		t.Parallel()
		eng := &countingEngine{Fake: containertest.New()}
		port := freeTestPort(t)
		mgr := service.New(service.Options{
			Engine: eng,
			Clock:  clock.Real(),
			Hosts:  []string{"127.0.0.1"},
			Prefix: "test-direct",
			Proxy:  func() bool { return false },
		})
		t.Cleanup(func() { mgr.Close(context.Background()) })

		mgr.Serve(service.Service{Engine: hostNetworkRedisManifest(t), Version: "7", Port: port})
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

		ping := func() {
			t.Helper()
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatalf("dial %s: %v", addr, err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			io.WriteString(conn, "*1\r\n$4\r\nPING\r\n")
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil || line != "+PONG\r\n" {
				t.Fatalf("PING = %q, %v", line, err)
			}
		}

		// First connection wakes the container via Barn's wake-up listener.
		ping()
		// Container now holds Service.Port directly.
		published, running, err := eng.Running(context.Background(), "test-direct-redis-7", 6379)
		if err != nil || !running || published != addr {
			t.Fatalf("direct container running=%t published=%q err=%v, want running at %s", running, published, err, addr)
		}
		// Subsequent connections talk directly to the container with zero proxy.
		for range 5 {
			ping()
		}

		// Down stops the container and re-binds Barn's wake-up listener.
		if err := mgr.Down(context.Background(), "redis:7"); err != nil {
			t.Fatalf("Down: %v", err)
		}
		// Next connection wakes it again seamlessly.
		ping()
		if got := eng.startCalls.Load(); got != 2 {
			t.Fatalf("startCalls = %d, want 2", got)
		}
	})
}
