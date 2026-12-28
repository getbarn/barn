package daemon

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/config"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/paths"
	"github.com/getbarn/barn/internal/plugin"
	"github.com/getbarn/barn/internal/recipe"
	"github.com/getbarn/barn/internal/registry"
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

	d := &Daemon{services: mgr, log: slog.New(slog.DiscardHandler)}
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

type failStopNamedEngine struct {
	*containertest.Fake
	failName string
}

func (e *failStopNamedEngine) Stop(ctx context.Context, name string) error {
	if name == e.failName {
		return errors.New("stop failed for " + name)
	}
	return e.Fake.Stop(ctx, name)
}

func TestUpdateServicesRollsBackOnFailure(t *testing.T) {
	t.Parallel()
	eng := &failStopNamedEngine{Fake: containertest.New(), failName: "test-rb-redis-7"}
	parseRedis := func(cmd string) *engine.Manifest {
		m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
data_dir = "/data"
command = ["redis-server", "`+cmd+`"]
[[ready]]
kind = "redis-ping"
`))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	oldManifest := parseRedis("--appendonly no")
	newManifest := parseRedis("--appendonly yes")

	freePort := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := ln.Addr().(*net.TCPAddr).Port
		ln.Close()
		return p
	}
	mgr := service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-rb",
	})
	t.Cleanup(func() { mgr.Close(context.Background()) })
	mgr.Serve(service.Service{Engine: oldManifest, Version: "6", Port: freePort()})
	mgr.Serve(service.Service{Engine: oldManifest, Version: "7", Port: freePort()})
	if err := mgr.Up(context.Background(), "redis:6"); err != nil {
		t.Fatalf("Up redis:6: %v", err)
	}
	if err := mgr.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up redis:7: %v", err)
	}

	d := &Daemon{services: mgr, log: slog.New(slog.DiscardHandler)}
	old := plugin.Plugin{
		Manifest: plugin.Manifest{Name: "redis", Version: "1.1.0"},
		Engines:  []*engine.Manifest{oldManifest},
	}
	err := d.pluginAddHooks(context.Background()).BeforeCommit(plugin.Plugin{
		Manifest: plugin.Manifest{Name: "redis", Version: "1.2.0"},
		Engines:  []*engine.Manifest{newManifest},
	}, &old)
	if err == nil {
		t.Fatal("BeforeCommit succeeded when stopping redis:7 failed")
	}
	// redis:6 (which succeeded first) must be rolled back to oldManifest, and
	// redis:7 must still hold oldManifest.
	for _, name := range []string{"redis:6", "redis:7"} {
		st, ok := mgr.Status(name)
		if !ok {
			t.Fatalf("missing status for %s", name)
		}
		if st.Engine != oldManifest {
			t.Fatalf("%s Engine was not rolled back to oldManifest", name)
		}
	}
}

func TestWarmDirectServicesRegistersNewlyConfiguredService(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := paths.Paths{
		ConfigDir: filepath.Join(dir, "config"),
		StateDir:  filepath.Join(dir, "state"),
		CacheDir:  filepath.Join(dir, "cache"),
		Socket:    filepath.Join(dir, "barn.sock"),
	}
	if err := os.MkdirAll(p.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.GlobalConfig(), []byte("service_proxy = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(dir, "src-redis")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(`{"name":"redis","version":"1.1.0","api_version":2,"engines":["redis.toml"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// redis:6 listens on port/10*100+6 (engine.Manifest.Ports): pick a port
	// for which that is free, below the Supervisor's ports (20000 up) and
	// the ephemeral ones, which other tests take at random.
	var port int
	for try := 0; ; try++ {
		if try == 100 {
			t.Fatal("no free port for redis:6")
		}
		port = 1100 + rand.IntN(900)
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port/10*100+6)))
		if err == nil {
			ln.Close()
			break
		}
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "redis.toml"), []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = `+strconv.Itoa(port)+`
host_network = true
data_dir = "/data"
[[ready]]
kind = "redis-ping"
`), 0o644); err != nil {
		t.Fatal(err)
	}

	host, err := plugin.Open(plugin.Options{Dir: p.Plugins(), GlobalConfig: p.GlobalConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	if _, _, err := host.Add(pluginDir); err != nil {
		t.Fatalf("host.Add: %v", err)
	}
	reg, err := registry.Open(p.Registry())
	if err != nil {
		t.Fatal(err)
	}
	eng := containertest.New()
	d := &Daemon{
		cfg:      Config{Paths: p, ServiceHosts: []string{"127.0.0.1"}},
		log:      slog.New(slog.DiscardHandler),
		plugins:  host,
		registry: reg,
	}
	d.services = service.New(service.Options{
		Engine: eng,
		Clock:  clock.Real(),
		Hosts:  []string{"127.0.0.1"},
		Prefix: "test-warm-new",
		Proxy:  d.serviceProxy,
	})
	t.Cleanup(func() { d.services.Close(context.Background()) })

	// redis:6 has NOT been served yet; warmDirectServices must register and
	// start it so newly configured versions are warmed before process launch.
	_ = config.FileName
	d.warmDirectServices(context.Background(), []recipe.Service{{Engine: "redis", Version: "6"}})
	st, ok := d.services.Status("redis:6")
	if !ok || st.State != service.Running {
		t.Fatalf("redis:6 status after warmDirectServices = (%+v, %v), want Running", st, ok)
	}
}

type blockStopEngine struct {
	*containertest.Fake
	target      string
	stopEntered chan struct{}
	once        sync.Once
	releaseStop chan struct{}
}

func (e *blockStopEngine) Stop(ctx context.Context, name string) error {
	if name == e.target {
		e.once.Do(func() { close(e.stopEntered) })
		<-e.releaseStop
	}
	return e.Fake.Stop(ctx, name)
}

func TestServiceRegisteredDuringPluginUpdateReceivesNewEngine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := paths.Paths{
		ConfigDir: filepath.Join(dir, "config"),
		StateDir:  filepath.Join(dir, "state"),
		CacheDir:  filepath.Join(dir, "cache"),
		Socket:    filepath.Join(dir, "barn.sock"),
	}
	if err := os.MkdirAll(p.ConfigDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writePlugin := func(sub, ver, cmdLine string) string {
		pd := filepath.Join(dir, sub)
		if err := os.MkdirAll(pd, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pd, "plugin.json"), []byte(`{"name":"redis","version":"`+ver+`","api_version":1,"engines":["redis.toml"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pd, "redis.toml"), []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
data_dir = "/data"
`+cmdLine+`
[[ready]]
kind = "redis-ping"
`), 0o644); err != nil {
			t.Fatal(err)
		}
		return pd
	}
	v1 := writePlugin("src-v1", "1.0.0", "")
	v2 := writePlugin("src-v2", "1.1.0", `command = ["redis-server", "--appendonly", "yes"]`)

	host, err := plugin.Open(plugin.Options{Dir: p.Plugins(), GlobalConfig: p.GlobalConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	if _, _, err := host.Add(v1); err != nil {
		t.Fatal(err)
	}
	reg, err := registry.Open(p.Registry())
	if err != nil {
		t.Fatal(err)
	}
	eng := &blockStopEngine{
		Fake:        containertest.New(),
		target:      "test-race-upd-redis-7",
		stopEntered: make(chan struct{}),
		releaseStop: make(chan struct{}),
	}
	d := &Daemon{
		cfg:      Config{Paths: p, ServiceHosts: []string{"127.0.0.1"}},
		log:      slog.New(slog.DiscardHandler),
		plugins:  host,
		registry: reg,
		services: service.New(service.Options{
			Engine: eng,
			Clock:  clock.Real(),
			Hosts:  []string{"127.0.0.1"},
			Prefix: "test-race-upd",
		}),
	}
	t.Cleanup(func() { d.services.Close(context.Background()) })

	// Register and start redis:7 under v1.
	d.serveServices([]recipe.Service{{Engine: "redis", Version: "7"}})
	if err := d.services.Up(context.Background(), "redis:7"); err != nil {
		t.Fatalf("Up redis:7: %v", err)
	}

	// Start updating plugin to v2; it blocks while stopping redis:7.
	updDone := make(chan error, 1)
	go func() {
		_, _, err := d.plugins.AddFromWithHook(v2, plugin.CatalogSource, d.pluginAddHooks(context.Background()))
		updDone <- err
	}()
	<-eng.stopEntered

	// Register redis:6 concurrently while v2 update is in flight.
	d.serveServices([]recipe.Service{{Engine: "redis", Version: "6"}})
	close(eng.releaseStop)

	if err := <-updDone; err != nil {
		t.Fatalf("plugin update failed: %v", err)
	}
	st, ok := d.services.Status("redis:6")
	if !ok {
		t.Fatal("redis:6 not served")
	}
	if len(st.Engine.Command) == 0 || st.Engine.Command[0] != "redis-server" {
		t.Fatalf("redis:6 registered during Plugin update retained stale Engine command %v", st.Engine.Command)
	}
}
