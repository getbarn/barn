package daemon

import (
	"context"
	"net"
	"runtime"
	"sync"
	"testing"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/service"
)

type notifyStartEngine struct {
	*containertest.Fake
	once    sync.Once
	entered chan struct{}
}

func (e *notifyStartEngine) Start(ctx context.Context, spec container.Spec) (string, error) {
	e.once.Do(func() { close(e.entered) })
	return e.Fake.Start(ctx, spec)
}

func TestControlServicesDoesNotPanicOnConcurrentUnserve(t *testing.T) {
	t.Parallel()
	eng := &notifyStartEngine{Fake: containertest.New(), entered: make(chan struct{})}
	release := eng.HoldStarts()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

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
		Prefix: "test-ctrl-unserve",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: m, Version: "7", Port: port})

	d := &Daemon{services: mgr}
	done := make(chan error, 1)
	go func() {
		_, err := d.controlServices(context.Background(), "up", api.ServiceRequest{Name: "redis:7"})
		done <- err
	}()

	// Wait until Up has entered Start (past pickServices), then Unserve
	// concurrently while Up is blocked in Start so Status("redis:7") returns
	// ok=false immediately after Up finishes.
	<-eng.entered
	unserveDone := make(chan error, 1)
	go func() {
		unserveDone <- mgr.Unserve(context.Background(), "redis:7")
	}()
	// Wait until Unserve has removed the Service from Manager before releasing
	// Start so Status("redis:7") is deterministically ok=false when Up returns.
	for {
		if _, ok := mgr.Status("redis:7"); !ok {
			break
		}
		runtime.Gosched()
	}
	release()

	if err := <-unserveDone; err != nil {
		t.Fatalf("Unserve: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("controlServices succeeded after concurrent Unserve, want error")
	}
}
