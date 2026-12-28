package service_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

	ping := func() error {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			return fmt.Errorf("dial %s: %w", addr, err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(conn, "*1\r\n$4\r\nPING\r\n")
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil || line != "+PONG\r\n" {
			return fmt.Errorf("PING = %q, %v", line, err)
		}
		return nil
	}

	// Warm start.
	if err := ping(); err != nil {
		t.Fatal(err)
	}
	beforeRunning := eng.runningCalls.Load()

	// 25 concurrent connections must make zero Engine.Running inspect calls.
	errCh := make(chan error, 25)
	var wg sync.WaitGroup
	for range 25 {
		wg.Go(func() {
			errCh <- ping()
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := eng.runningCalls.Load() - beforeRunning; got != 0 {
		t.Fatalf("steady-state connections made %d Engine.Running calls, want 0", got)
	}

	// Killing the container behind Barn's back recovers on the next connection.
	eng.Kill("test-fast-redis-7")
	if err := ping(); err != nil {
		t.Fatal(err)
	}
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

type failingExecEngine struct {
	*containertest.Fake
	execCalls atomic.Int64
	execErr   error
}

func (e *failingExecEngine) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	e.execCalls.Add(1)
	if e.execErr != nil {
		return container.Output{}, e.execErr
	}
	return e.Fake.Exec(ctx, name, cmd)
}

func TestUpdateUnchangedHostNetworkEngineDoesNotStopRunningService(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-upd-same",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	m := hostNetworkRedisManifest(t)
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up: %v", err)
	}
	// Updating with an identical HostNetwork manifest must NOT stop the running
	// container even though its backend port came from the 15000–19999 pool.
	if err := mgr.Update(context.Background(), service.Service{Engine: hostNetworkRedisManifest(t), Version: "7"}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	st, ok := mgr.Status("redis:7")
	if !ok || st.State != service.Running {
		t.Fatalf("status after unchanged Update = %+v, ok=%v; want Running", st, ok)
	}
	if !eng.IsRunning("test-upd-same-redis-7") {
		t.Fatal("container was stopped by unchanged Update")
	}
}

func TestHostNetworkBridgeFallback(t *testing.T) {
	t.Parallel()
	fake := containertest.New()
	fake.SetHostNetworkSupport(false)
	var seenSpec container.Spec
	eng := &recordingStartEngine{Fake: fake, onStart: func(s container.Spec) { seenSpec = s }}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-bridge-fb",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: hostNetworkRedisManifest(t), Version: "7", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up with bridge fallback: %v", err)
	}
	if seenSpec.NetworkMode != "" {
		t.Fatalf("NetworkMode = %q, want empty (bridge fallback)", seenSpec.NetworkMode)
	}
	if !strings.Contains(strings.Join(seenSpec.Cmd, " "), "--bind 0.0.0.0 --port 6379") {
		t.Fatalf("bridge fallback Cmd = %q, want 0.0.0.0 and standard port 6379", seenSpec.Cmd)
	}
}

type recordingStartEngine struct {
	*containertest.Fake
	onStart func(container.Spec)
}

func (e *recordingStartEngine) Start(ctx context.Context, spec container.Spec) (string, error) {
	if e.onStart != nil {
		e.onStart(spec)
	}
	return e.Fake.Start(ctx, spec)
}

func TestExecOnlyRetriesErrNotRunning(t *testing.T) {
	t.Parallel()
	eng := &failingExecEngine{Fake: containertest.New()}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-exec-retry",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: redisManifest(t), Version: "7", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up: %v", err)
	}

	// Ambiguous post-start error (not ErrNotRunning) must NOT be retried.
	eng.execErr = errors.New("stream truncated after exec started")
	if _, err := mgr.Exec(context.Background(), "redis:7", []string{"true"}); err == nil {
		t.Fatal("Exec succeeded unexpectedly")
	}
	if got := eng.execCalls.Load(); got != 1 {
		t.Fatalf("post-start error execCalls = %d, want 1 (no retry)", got)
	}

	// Container stopped behind Barn's back returns ErrNotRunning -> restarted and retried once.
	eng.execErr = nil
	eng.execCalls.Store(0)
	eng.Kill("test-exec-retry-redis-7")
	if _, err := mgr.Exec(context.Background(), "redis:7", []string{"true"}); err != nil {
		t.Fatalf("Exec after Kill: %v", err)
	}
	if got := eng.execCalls.Load(); got != 2 {
		t.Fatalf("ErrNotRunning execCalls = %d, want 2 (1 initial + 1 retry)", got)
	}
}

func TestDirectModeFailedStartRestoresListenerAndPreservesError(t *testing.T) {
	t.Parallel()
	eng := containertest.New()
	// Serve an image whose readiness probe will never pass so waitReady times out
	// while the fake container is still holding Service.Port.
	eng.Serve("docker.io/library/slowdb", func(ln net.Listener, _ container.Spec, _ *containertest.Volume) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	})
	m, err := engine.Parse("slowdb.toml", []byte(`
name = "slowdb"
default_version = "1"
image = "docker.io/library/slowdb"
port = 6379
host_network = true
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-direct-fail",
		Proxy:        func() bool { return false },
		StartTimeout: 150 * time.Millisecond,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: m, Version: "1", Port: port})
	err = mgr.Up(context.Background(), "slowdb:1")
	if err == nil {
		t.Fatal("Up succeeded unexpectedly")
	}
	// A still-initializing container must NOT be killed on StartTimeout/cancel
	// (preventing broken first-time initdb volumes); Down stops it and restores
	// the wake-up listener.
	if !eng.IsRunning("test-direct-fail-slowdb-1") {
		t.Fatal("still-initializing container was killed on timeout")
	}
	st, ok := mgr.Status("slowdb:1")
	if !ok || !strings.Contains(st.Error, "wasn't ready") {
		t.Fatalf("status error = %q, want readiness error preserved", st.Error)
	}
	if err := mgr.Down(context.Background(), "slowdb:1"); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if eng.IsRunning("test-direct-fail-slowdb-1") {
		t.Fatal("container still running after Down")
	}
	// Wake-up listener must be bound again on port after Down.
	conn, derr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if derr != nil {
		t.Fatalf("wake-up listener not restored after Down: %v", derr)
	}
	conn.Close()
}

func TestCancelledInitLeavesContainerRunningAndReusesReservation(t *testing.T) {
	t.Parallel()
	eng := &countingEngine{Fake: containertest.New()}
	var ready atomic.Bool
	eng.Serve("docker.io/library/initdb", func(ln net.Listener, _ container.Spec, _ *containertest.Volume) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if !ready.Load() {
					return
				}
				buf := make([]byte, 64)
				_, _ = conn.Read(buf)
				_, _ = io.WriteString(conn, "+PONG\r\n")
			}(c)
		}
	})
	m, err := engine.Parse("initdb.toml", []byte(`
name = "initdb"
default_version = "1"
image = "docker.io/library/initdb"
port = 6379
host_network = true
data_dir = "/data"
command = ["initdb", "--bind", "{host}", "--port", "{port}"]
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-cancel-init",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: m, Version: "1", Port: freeTestPort(t)})

	// First Up is cancelled while the container is still initializing.
	cctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := mgr.Up(cctx, "initdb:1"); err == nil {
		t.Fatal("cancelled Up succeeded unexpectedly")
	}
	if !eng.IsRunning("test-cancel-init-initdb-1") {
		t.Fatal("cancelled Up killed initializing container")
	}
	addrBefore, _, _ := eng.Running(context.Background(), "test-cancel-init-initdb-1", 6379)

	// Container finishes initializing; next Up succeeds reusing the exact same
	// container and reserved backend port.
	ready.Store(true)
	if err := mgr.Up(context.Background(), "initdb:1"); err != nil {
		t.Fatalf("second Up after init completed: %v", err)
	}
	addrAfter, running, err := eng.Running(context.Background(), "test-cancel-init-initdb-1", 6379)
	if err != nil || !running || addrAfter != addrBefore {
		t.Fatalf("after recovery: running=%v addr=%q (want %q) err=%v", running, addrAfter, addrBefore, err)
	}
}

func TestBridgeFallbackCommandProbeReceivesStandardHostAndPorts(t *testing.T) {
	t.Parallel()
	fake := containertest.New()
	fake.SetHostNetworkSupport(false)
	var seenProbeCmd []string
	fake.AnswerCommands("docker.io/library/redis", func(_ context.Context, _ container.Spec, _ *containertest.Volume, cmd []string) container.Output {
		seenProbeCmd = append([]string(nil), cmd...)
		return container.Output{ExitCode: 0}
	})
	m, err := engine.Parse("cmdprobe.toml", []byte(`
name = "cmdprobe"
default_version = "1"
image = "docker.io/library/redis"
port = 6379
web_port = 8025
host_network = true
data_dir = "/data"
command = ["redis-server", "--bind", "{host}", "--port", "{port}"]
[[ready]]
kind = "command"
command = ["check", "{host}", "{port}", "{web_port}"]
`))
	if err != nil {
		t.Fatal(err)
	}
	fake.ServePort("docker.io/library/redis", 8025, containertest.MailpitWeb)
	mgr := service.New(service.Options{
		Engine: fake,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-cmdprobe-fb",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: m, Version: "1", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "cmdprobe:1"); err != nil {
		t.Fatalf("Up: %v", err)
	}
	want := []string{"check", "0.0.0.0", "6379", "8025"}
	if strings.Join(seenProbeCmd, " ") != strings.Join(want, " ") {
		t.Fatalf("bridge fallback probe cmd = %q, want %q", seenProbeCmd, want)
	}
}

type flakyRunningEngine struct {
	*containertest.Fake
	failRunning atomic.Bool
}

func (e *flakyRunningEngine) Running(ctx context.Context, name string, port int) (string, bool, error) {
	if e.failRunning.Load() {
		return "", false, errors.New("engine inspect failed")
	}
	return e.Fake.Running(ctx, name, port)
}

func TestWireReadinessRejectsInspectionError(t *testing.T) {
	t.Parallel()
	eng := &flakyRunningEngine{Fake: containertest.New()}
	eng.failRunning.Store(true)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-wire-inspect-err",
		StartTimeout: 150 * time.Millisecond,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: redisManifest(t), Version: "7", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "redis:7"); err == nil {
		t.Fatal("Up succeeded despite Engine.Running failing during wire readiness check")
	}
}

func TestAdoptedDirectServicePreservesIPv6CompanionListener(t *testing.T) {
	t.Parallel()
	// Check IPv6 loopback availability on this host.
	v6probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	v6probe.Close()

	eng := containertest.New()
	port := freeTestPort(t)
	m := hostNetworkRedisManifest(t)
	// Pre-start a direct container on 127.0.0.1:port before the Manager begins
	// serving it (simulating daemon restart over an already-running direct Service).
	spec := container.Spec{
		Name:         "test-adopt-v6-redis-7",
		Image:        "docker.io/library/redis:7",
		Labels:       map[string]string{"dev.getbarn.service": "redis:7"},
		Port:         6379,
		NetworkMode:  "host",
		Host:         "127.0.0.1",
		HostPort:     port,
		Volume:       "test-adopt-v6-redis-7",
		VolumeTarget: "/data",
		Env:          m.ContainerEnvFor("7", "127.0.0.1", port, 0),
		Cmd:          m.ContainerCmdFor("7", "127.0.0.1", port, 0),
	}
	if _, err := eng.Start(context.Background(), spec); err != nil {
		t.Fatalf("pre-start container: %v", err)
	}

	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1", "::1"},
		Prefix: "test-adopt-v6",
		Proxy:  func() bool { return false },
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})
	// Wait for background adoption.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := mgr.Status("redis:7"); ok && st.State == service.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st, ok := mgr.Status("redis:7"); !ok || st.State != service.Running {
		t.Fatalf("adopted status = %+v, want Running", st)
	}
	// IPv6 [::1]:port companion listener must forward to the adopted direct container.
	conn, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)), 2*time.Second)
	if err != nil {
		t.Fatalf("IPv6 dial to adopted direct Service failed: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	io.WriteString(conn, "*1\r\n$4\r\nPING\r\n")
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "+PONG\r\n" {
		t.Fatalf("IPv6 PING = %q, %v; want +PONG", line, err)
	}
}

type delayedPrepareEngine struct {
	*containertest.Fake
	mu           sync.Mutex
	blockFirst   bool
	prepareHit   chan struct{}
	releasePrep  chan struct{}
	failReady    bool
	startedPorts []int
}

func (e *delayedPrepareEngine) Running(ctx context.Context, name string, port int) (string, bool, error) {
	e.mu.Lock()
	shouldBlock := e.blockFirst
	if shouldBlock {
		e.blockFirst = false
	}
	e.mu.Unlock()
	if shouldBlock {
		close(e.prepareHit)
		<-e.releasePrep
	}
	return e.Fake.Running(ctx, name, port)
}

func (e *delayedPrepareEngine) Start(ctx context.Context, spec container.Spec) (string, error) {
	e.mu.Lock()
	e.startedPorts = append(e.startedPorts, spec.HostPort)
	e.mu.Unlock()
	return e.Fake.Start(ctx, spec)
}

func (e *delayedPrepareEngine) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	e.mu.Lock()
	fail := e.failReady
	e.mu.Unlock()
	if fail {
		return container.Output{ExitCode: 1, Stderr: []byte("initializing")}, nil
	}
	return container.Output{ExitCode: 0}, nil
}

func TestDelayedPrepareDoesNotLoseInitializingReservations(t *testing.T) {
	t.Parallel()
	eng := &delayedPrepareEngine{
		Fake:        containertest.New(),
		blockFirst:  true,
		prepareHit:  make(chan struct{}),
		releasePrep: make(chan struct{}),
		failReady:   true,
	}
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
[[ready]]
kind = "command"
command = ["true"]
`))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-delayed-prep",
		StartTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })

	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})
	<-eng.prepareHit
	// Release prepare only AFTER first Up cancels mid-waitReady? Wait: prepare
	// already holds s.lifecycle while blocked in Running, so release prepare
	// first to simulate a brand new container, OR test Up winning lifecycle
	// before prepare: instead block prepare BEFORE lifecycle by delaying its
	// inspection after a quick first return — wait, here we let prepare finish
	// as not-running, then verify a second delayed prepare isn't possible; to
	// truly reproduce Astra H1 (Up wins s.lifecycle before prepare runs), we
	// test with HoldStarts/Up racing Serve directly.
	close(eng.releasePrep)

	// Start Up and cancel during waitReady so container stays initializing with
	// reservations held.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel1()
	if err := mgr.Up(ctx1, "redis:7"); err == nil {
		t.Fatal("first Up succeeded while readiness probe fails")
	}

	// Now retry Up while still initializing, then let readiness succeed.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel2()
	if err := mgr.Up(ctx2, "redis:7"); err == nil {
		t.Fatal("second Up succeeded while readiness probe fails")
	}

	eng.mu.Lock()
	eng.failReady = false
	eng.mu.Unlock()
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("third Up after ready: %v", err)
	}

	eng.mu.Lock()
	ports := slices.Clone(eng.startedPorts)
	eng.mu.Unlock()
	if len(ports) < 2 {
		t.Fatalf("expected >= 2 starts, got %v", ports)
	}
	for i := 1; i < len(ports); i++ {
		if ports[i] != ports[0] {
			t.Fatalf("backend port changed across initializing retries: %v (want consistent %d)", ports, ports[0])
		}
	}
}

type asyncLateStartEngine struct {
	*containertest.Fake
	startEntered chan struct{}
	finishStart  chan struct{}
}

func (e *asyncLateStartEngine) Start(_ context.Context, spec container.Spec) (string, error) {
	// Intentionally ignore ctx cancellation to simulate an engine that already
	// accepted the create/start request and completes asynchronously.
	select {
	case <-e.startEntered:
	default:
		close(e.startEntered)
	}
	<-e.finishStart
	return e.Fake.Start(context.Background(), spec)
}

func TestCancelledAsyncStartDrainedByManagerClose(t *testing.T) {
	t.Parallel()
	eng := &asyncLateStartEngine{
		Fake:         containertest.New(),
		startEntered: make(chan struct{}),
		finishStart:  make(chan struct{}),
	}
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-async-start",
		StartTimeout: 5 * time.Second,
	})
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})

	upCtx, cancelUp := context.WithCancel(context.Background())
	upErr := make(chan error, 1)
	go func() {
		upErr <- mgr.Up(upCtx, "redis:7")
	}()
	<-eng.startEntered
	cancelUp()
	if err := <-upErr; err == nil {
		t.Fatal("cancelled Up succeeded unexpectedly")
	}

	// Complete the async Start AFTER Manager.Close starts; Manager.Close must
	// wait for Start to return and stop the late-starting container.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.Close(context.Background())
	}()
	time.Sleep(100 * time.Millisecond)
	close(eng.finishStart)
	<-closeDone

	if eng.IsRunning("test-async-start-redis-7") {
		t.Fatal("late-starting container remained running after Manager.Close")
	}
}

type failReadyDirectEngine struct {
	*containertest.Fake
	mu          sync.Mutex
	failReady   bool
	failRunning error
}

func (e *failReadyDirectEngine) Running(ctx context.Context, name string, port int) (string, bool, error) {
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	e.mu.Lock()
	err := e.failRunning
	e.mu.Unlock()
	if err != nil {
		return "", false, err
	}
	return e.Fake.Running(ctx, name, port)
}

func (e *failReadyDirectEngine) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	e.mu.Lock()
	fail := e.failReady
	e.mu.Unlock()
	if fail {
		return container.Output{ExitCode: 1, Stderr: []byte("booting")}, nil
	}
	return container.Output{ExitCode: 0}, nil
}

func TestDirectModeCancelledOrInspectFailRetainsOwnership(t *testing.T) {
	t.Parallel()
	eng := &failReadyDirectEngine{
		Fake:      containertest.New(),
		failReady: true,
	}
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
[[ready]]
kind = "command"
command = ["true"]
`))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-direct-own",
		Proxy:        func() bool { return false },
		StartTimeout: 5 * time.Second,
	})
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})

	// 1. First Up starts direct container and times out in waitReady (container
	// stays running and active).
	ctx1, cancel1 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel1()
	if err := mgr.Up(ctx1, "redis:7"); err == nil {
		t.Fatal("first Up succeeded while probe fails")
	}
	if !eng.IsRunning("test-direct-own-redis-7") {
		t.Fatal("direct container should remain running after waitReady timeout")
	}

	// 2. Second Up with already-cancelled context must NOT clear ownership.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mgr.Up(cancelledCtx, "redis:7"); err == nil {
		t.Fatal("cancelled Up succeeded")
	}

	// 3. Third Up with transient Running inspection failure must NOT report
	// "port is already in use" or clear ownership.
	eng.mu.Lock()
	eng.failRunning = errors.New("transient inspect failure")
	eng.mu.Unlock()
	if err := mgr.Up(context.Background(), "redis:7"); err == nil || strings.Contains(err.Error(), "already in use") {
		t.Fatalf("Up during inspect failure = %v, want non-port-conflict error", err)
	}

	// 4. Restore engine availability; Manager.Close must still know about and
	// stop the direct container.
	eng.mu.Lock()
	eng.failRunning = nil
	eng.mu.Unlock()
	mgr.Close(context.Background())
	if eng.IsRunning("test-direct-own-redis-7") {
		t.Fatal("direct container remained running after Manager.Close")
	}
}

type emptyAddrEngine struct {
	*containertest.Fake
}

func (e *emptyAddrEngine) Running(ctx context.Context, name string, port int) (string, bool, error) {
	_, running, err := e.Fake.Running(ctx, name, port)
	if !running || err != nil {
		return "", running, err
	}
	// Simulate an engine returning an empty published address while running.
	return "", true, nil
}

func TestWaitReadyRejectsEmptyPublishedAddress(t *testing.T) {
	t.Parallel()
	eng := &emptyAddrEngine{Fake: containertest.New()}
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
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-empty-addr",
		StartTimeout: 300 * time.Millisecond,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})

	if err := mgr.Up(context.Background(), "redis:7"); err == nil {
		t.Fatal("Up succeeded when Running returned an empty published address")
	}
}

func TestUnserveFailedStopRetainedForManagerClose(t *testing.T) {
	t.Parallel()
	eng := containertest.New()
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
	port := freeTestPort(t)
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-unserve-retain",
	})
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up: %v", err)
	}

	// Make Stop fail during Unserve.
	eng.SetUnavailable(errors.New("socket down"))
	if err := mgr.Unserve(context.Background(), "redis:7"); err == nil {
		t.Fatal("Unserve succeeded while engine unavailable")
	}
	if !eng.IsRunning("test-unserve-retain-redis-7") {
		t.Fatal("container stopped unexpectedly while engine unavailable")
	}

	// Restore engine and Close Manager: the retained unserved container must
	// still be stopped cleanly.
	eng.SetUnavailable(nil)
	mgr.Close(context.Background())
	if eng.IsRunning("test-unserve-retain-redis-7") {
		t.Fatal("unserved container orphaned after Manager.Close")
	}
}

func TestLateDockerStartCleanupOnDeadlineDownAndClose(t *testing.T) {
	t.Parallel()
	parseRedis := func() *engine.Manifest {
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

	for _, mode := range []string{"deadline", "down", "close"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			sock := filepath.Join(t.TempDir(), "docker.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var running bool
			var stops int
			var labels map[string]string
			startEntered := make(chan struct{})
			var enterOnce sync.Once
			releaseStart := make(chan struct{})

			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				p := strings.TrimPrefix(r.URL.Path, "/"+container.APIVersion)
				switch {
				case r.Method == http.MethodGet && strings.HasPrefix(p, "/images/"):
					w.WriteHeader(http.StatusOK)
				case r.Method == http.MethodGet && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
					mu.Lock()
					hasLabels := labels != nil
					isRun := running
					lbl := labels
					mu.Unlock()
					if !hasLabels {
						http.Error(w, "not found", http.StatusNotFound)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{
						"Id":     "late-id-1",
						"Config": map[string]any{"Image": "docker.io/library/redis:7", "Labels": lbl},
						"State":  map[string]any{"Running": isRun},
						"NetworkSettings": map[string]any{
							"Ports": map[string]any{
								"6379/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": "19999"}},
							},
						},
					})
				case r.Method == http.MethodPost && p == "/containers/create":
					var body struct {
						Labels map[string]string `json:"Labels"`
					}
					json.NewDecoder(r.Body).Decode(&body)
					mu.Lock()
					labels = body.Labels
					mu.Unlock()
					w.WriteHeader(http.StatusCreated)
					json.NewEncoder(w).Encode(map[string]string{"Id": "late-id-1"})
				case r.Method == http.MethodPost && strings.HasSuffix(p, "/start"):
					enterOnce.Do(func() { close(startEntered) })
					<-releaseStart
					mu.Lock()
					running = true
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				case r.Method == http.MethodPost && strings.HasSuffix(p, "/stop"):
					mu.Lock()
					stops++
					running = false
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			})}
			go srv.Serve(ln)
			t.Cleanup(func() {
				srv.Close()
				ln.Close()
			})

			startTimeout := 5 * time.Second
			if mode == "deadline" {
				startTimeout = 150 * time.Millisecond
			}
			mgr := service.New(service.Options{
				Engine:       container.NewDocker(sock),
				Clock:        clock.Real(),
				Hosts:        []string{"127.0.0.1"},
				Prefix:       "test-late-" + mode,
				StartTimeout: startTimeout,
			})
			mgr.Serve(service.Service{Engine: parseRedis(), Version: "7", Port: freeTestPort(t)})

			upCtx, cancelUp := context.WithCancel(context.Background())
			upErr := make(chan error, 1)
			go func() {
				upErr <- mgr.Up(upCtx, "redis:7")
			}()
			<-startEntered
			cancelUp()
			if err := <-upErr; err == nil {
				t.Fatal("cancelled Up succeeded")
			}

			switch mode {
			case "deadline":
				// Let StartTimeout expire while /start is delayed, then release /start and Close.
				time.Sleep(250 * time.Millisecond)
				close(releaseStart)
				time.Sleep(50 * time.Millisecond)
				mgr.Close(context.Background())
			case "down":
				// Exercise Down with a short deadline BEFORE releasing delayed /start;
				// Manager.Close must still stop the container once /start completes.
				dctx, dcancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
				_ = mgr.Down(dctx, "redis:7")
				dcancel()
				close(releaseStart)
				time.Sleep(50 * time.Millisecond)
				mgr.Close(context.Background())
			case "close":
				closeDone := make(chan struct{})
				go func() {
					defer close(closeDone)
					mgr.Close(context.Background())
				}()
				time.Sleep(80 * time.Millisecond)
				close(releaseStart)
				<-closeDone
			}

			mu.Lock()
			stillRunning, stopCount := running, stops
			mu.Unlock()
			if stillRunning || stopCount == 0 {
				t.Fatalf("mode=%s: accepted start escaped cleanup: running=%v stops=%d", mode, stillRunning, stopCount)
			}
		})
	}
}

func TestDirectWatchdogDoesNotPromoteRejectedSpecContainer(t *testing.T) {
	t.Parallel()
	eng := containertest.New()
	oldManifest, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
command = ["redis-server", "--old-flag"]
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	newManifest, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
command = ["redis-server", "--new-flag"]
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	port := freeTestPort(t)
	// Pre-start a direct container with the OLD manifest (simulating daemon crash before upgrade).
	oldSpec := container.Spec{
		Name:         "test-stale-watch-redis-7",
		Image:        "docker.io/library/redis:7",
		Labels:       map[string]string{"dev.getbarn.service": "redis:7"},
		Port:         6379,
		NetworkMode:  "host",
		Host:         "127.0.0.1",
		HostPort:     port,
		Volume:       "test-stale-watch-redis-7",
		VolumeTarget: "/data",
		Env:          oldManifest.ContainerEnvFor("7", "127.0.0.1", port, 0),
		Cmd:          oldManifest.ContainerCmdFor("7", "127.0.0.1", port, 0),
	}
	if _, err := eng.Start(context.Background(), oldSpec); err != nil {
		t.Fatalf("pre-start old container: %v", err)
	}

	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-stale-watch",
		Proxy:  func() bool { return false },
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: newManifest, Version: "7", Port: port})

	// Wait past one directWatchInterval (2s): watchdog must NOT promote the
	// outdated container to Running.
	time.Sleep(2400 * time.Millisecond)
	if st, ok := mgr.Status("redis:7"); !ok || st.State == service.Running {
		t.Fatalf("watchdog promoted stale-spec container: status=%+v", st)
	}
	// Calling Up must now recreate the container with newManifest.
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up with new manifest: %v", err)
	}
	newSpec := oldSpec
	newSpec.Cmd = newManifest.ContainerCmdFor("7", "127.0.0.1", port, 0)
	if ok, err := eng.SpecMatches(context.Background(), newSpec); err != nil || !ok {
		t.Fatalf("container after Up does not match new spec: ok=%v err=%v", ok, err)
	}
}

func TestExecRetryRejectsRotatedContainerWithMismatchedSpec(t *testing.T) {
	t.Parallel()
	// Start a real in-process Redis responder so readiness passes for the container.
	redisLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer redisLn.Close()
	redisPort := strconv.Itoa(redisLn.Addr().(*net.TCPAddr).Port)
	go func() {
		for {
			c, err := redisLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if strings.Contains(line, "PING") {
						io.WriteString(conn, "+PONG\r\n")
					}
				}
			}(c)
		}
	}()

	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curID := ""
	curImage := ""
	var curLabels map[string]string
	var curRunning bool
	var execIDs []string
	var createCount int

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/"+container.APIVersion)
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/images/"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
			if curID == "" {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"Id":     curID,
				"Config": map[string]any{"Image": curImage, "Labels": curLabels},
				"State":  map[string]any{"Running": curRunning},
				"NetworkSettings": map[string]any{
					"Ports": map[string]any{
						"6379/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": redisPort}},
					},
				},
			})
		case r.Method == http.MethodPost && p == "/containers/create":
			var body struct {
				Image  string            `json:"Image"`
				Labels map[string]string `json:"Labels"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			createCount++
			curID = fmt.Sprintf("good-%d", createCount)
			curImage = body.Image
			curLabels = body.Labels
			curRunning = false
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"Id": curID})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/start"):
			curRunning = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/stop"):
			curRunning = false
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/containers/"):
			curID = ""
			curRunning = false
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/exec"):
			target := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/exec")
			execIDs = append(execIDs, target)
			json.NewEncoder(w).Encode(map[string]string{"Id": "ex-1"})
		case r.Method == http.MethodPost && p == "/exec/ex-1/start":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && p == "/exec/ex-1/json":
			json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": 0})
		default:
			http.NotFound(w, r)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() {
		srv.Close()
		ln.Close()
	})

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
	mgr := service.New(service.Options{
		Engine: container.NewDocker(sock),
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-exec-rot",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: freeTestPort(t)})
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up: %v", err)
	}

	// Externally replace the container with a different ID, image, and spec
	// fingerprint while keeping dev.getbarn.service.
	mu.Lock()
	curID = "rogue-rotated-id"
	curImage = "docker.io/library/busybox:latest"
	curLabels = map[string]string{
		"dev.getbarn.service": "redis:7",
		"dev.getbarn.image":   "docker.io/library/busybox:latest",
		"dev.getbarn.spec":    "wrong-fingerprint",
	}
	curRunning = true
	mu.Unlock()

	if _, err := mgr.Exec(context.Background(), "redis:7", []string{"redis-cli", "PING"}); err != nil {
		t.Fatalf("Exec after recreation: %v", err)
	}
	mu.Lock()
	gotExecs := slices.Clone(execIDs)
	mu.Unlock()
	if slices.Contains(gotExecs, "rogue-rotated-id") {
		t.Fatalf("Manager.Exec executed on mismatched rotated container: execIDs=%v", gotExecs)
	}
	if !slices.Contains(gotExecs, "good-2") {
		t.Fatalf("Manager.Exec did not recreate container before running command: execIDs=%v", gotExecs)
	}
}

func TestUpHonorsDeadlineWhilePrepareHoldsLifecycle(t *testing.T) {
	t.Parallel()
	eng := &delayedPrepareEngine{
		Fake:        containertest.New(),
		blockFirst:  true,
		prepareHit:  make(chan struct{}),
		releasePrep: make(chan struct{}),
	}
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
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-up-deadline",
	})
	t.Cleanup(func() {
		select {
		case <-eng.releasePrep:
		default:
			close(eng.releasePrep)
		}
		mgr.Close(context.Background())
	})
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: freeTestPort(t)})
	<-eng.prepareHit

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	err = mgr.Up(ctx, "redis:7")
	elapsed := time.Since(start)
	close(eng.releasePrep)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Up error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 300*time.Millisecond {
		t.Fatalf("Up blocked %s waiting on prepare's lifecycle lock (deadline 80ms)", elapsed)
	}
}

func TestUpdateInactiveHostNetworkServiceSucceedsWhenEngineUnavailable(t *testing.T) {
	t.Parallel()
	eng := containertest.New()
	oldManifest, err := engine.Parse("redis.toml", []byte(`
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
	newManifest, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
host_network = true
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-upd-inactive",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: oldManifest, Version: "7", Port: freeTestPort(t)})

	eng.SetUnavailable(errors.New("podman stopped"))
	if err := mgr.Update(context.Background(), service.Service{Engine: newManifest, Version: "7"}); err != nil {
		t.Fatalf("Update on inactive Service failed while engine unavailable: %v", err)
	}
	st, ok := mgr.Status("redis:7")
	if !ok || !st.Engine.HostNetwork {
		t.Fatalf("inactive Service was not updated to host_network manifest: %+v", st)
	}
}
