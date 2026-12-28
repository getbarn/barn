package service

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/engine"
)

func TestReserveBackendPortNoCollisionAcrossConcurrentSameKey(t *testing.T) {
	t.Parallel()
	// Two reservations for the exact same key (or colliding FNV-1a keys like
	// barn-postgres-16.5-bookworm and barn-postgres-17.8-bookworm) must receive
	// distinct ports while held, and releasing allows reuse.
	r1, err := reserveBackendPort("127.0.0.1", "barn-postgres-16.5-bookworm")
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	defer r1.release()

	r2, err := reserveBackendPort("127.0.0.1", "barn-postgres-17.8-bookworm")
	if err != nil {
		t.Fatalf("second reserve: %v", err)
	}
	defer r2.release()

	if r1.port == r2.port {
		t.Fatalf("colliding keys received same backend port %d", r1.port)
	}

	reusedPort := r1.port
	r1.release()

	r3, err := reserveBackendPort("127.0.0.1", "barn-postgres-16.5-bookworm")
	if err != nil {
		t.Fatalf("re-reserve after release: %v", err)
	}
	defer r3.release()
	if r3.port != reusedPort {
		t.Fatalf("port after release = %d, want reused %d", r3.port, reusedPort)
	}
}

type toggleReadyEngine struct {
	*containertest.Fake
	mu        sync.Mutex
	failReady bool
	ports     []int
}

func (e *toggleReadyEngine) Start(ctx context.Context, spec container.Spec) (string, error) {
	e.mu.Lock()
	e.ports = append(e.ports, spec.HostPort)
	e.mu.Unlock()
	return e.Fake.Start(ctx, spec)
}

func (e *toggleReadyEngine) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	e.mu.Lock()
	fail := e.failReady
	e.mu.Unlock()
	if fail {
		return container.Output{ExitCode: 1, Stderr: []byte("init")}, nil
	}
	return container.Output{ExitCode: 0}, nil
}

func TestDelayedPrepareSkipsAlreadyActiveInitializingContainer(t *testing.T) {
	t.Parallel()
	eng := &toggleReadyEngine{Fake: containertest.New(), failReady: true}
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	mgr := New(Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-delay-prep-int",
		StartTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(Service{Engine: m, Version: "7", Port: port})

	// Cancel first Up mid-waitReady so containerActive=true with reservations held.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel1()
	if err := mgr.Up(ctx1, "redis:7"); err == nil {
		t.Fatal("first Up succeeded unexpectedly")
	}

	s, ok := mgr.lookup("redis:7")
	if !ok {
		t.Fatal("missing managed service")
	}
	s.lifecycle.Lock()
	beforeRes := len(s.reservedPorts)
	var beforePort int
	if beforeRes > 0 {
		beforePort = s.reservedPorts[0].port
	}
	s.lifecycle.Unlock()
	if beforeRes != 1 || beforePort == 0 {
		t.Fatalf("expected 1 held port reservation after cancelled waitReady, got %d (port %d)", beforeRes, beforePort)
	}

	// Simulate delayed prepare() running now while s.state == Stopped and
	// s.containerActive == true: it must NOT overwrite s.reservedPorts.
	s.prepare()

	s.lifecycle.Lock()
	afterRes := len(s.reservedPorts)
	var afterPort int
	if afterRes > 0 {
		afterPort = s.reservedPorts[0].port
	}
	s.lifecycle.Unlock()
	if afterRes != 1 || afterPort != beforePort {
		t.Fatalf("delayed prepare clobbered reservations: got %d (port %d), want 1 (port %d)", afterRes, afterPort, beforePort)
	}

	// Retrying Up must keep the exact same backend port.
	eng.mu.Lock()
	eng.failReady = false
	eng.mu.Unlock()
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("retry Up: %v", err)
	}
	eng.mu.Lock()
	ports := append([]int(nil), eng.ports...)
	eng.mu.Unlock()
	if len(ports) < 2 || ports[0] != ports[1] {
		t.Fatalf("backend ports across retry = %v, want identical ports", ports)
	}
}

func TestDirectWatchdogPromotesInitializingContainerOnceReady(t *testing.T) {
	t.Parallel()
	eng := &toggleReadyEngine{Fake: containertest.New(), failReady: true}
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	mgr := New(Options{
		Engine:       eng,
		Clock:        clock.Real(),
		Hosts:        []string{"127.0.0.1"},
		Prefix:       "test-direct-promote",
		Proxy:        func() bool { return false },
		StartTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(Service{Engine: m, Version: "7", Port: port})

	ctx1, cancel1 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel1()
	if err := mgr.Up(ctx1, "redis:7"); err == nil {
		t.Fatal("first Up succeeded unexpectedly")
	}

	// Let readiness pass: direct watchdog should promote the container to
	// Running and clear the timeout error automatically.
	eng.mu.Lock()
	eng.failReady = false
	eng.mu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, ok := mgr.Status("redis:7"); ok && st.State == Running && st.Error == "" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	st, _ := mgr.Status("redis:7")
	t.Fatalf("direct watchdog did not promote ready container: status=%+v", st)
}
