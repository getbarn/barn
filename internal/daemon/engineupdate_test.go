package daemon

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/paths"
	"github.com/getbarn/barn/internal/plugin"
	"github.com/getbarn/barn/internal/recipe"
	"github.com/getbarn/barn/internal/registry"
	"github.com/getbarn/barn/internal/service"
)

// updateEngine blocks the first Stop of redis:7 until release is closed, and
// fails every Stop of redis:6.
type updateEngine struct {
	*blockStopEngine
}

func (e updateEngine) Stop(ctx context.Context, name string) error {
	if name == "upd-redis-6" {
		return errors.New("stop failed")
	}
	return e.blockStopEngine.Stop(ctx, name)
}

// updateFixture is a daemon with redis 1.0.0 installed and redis:7 running.
type updateFixture struct {
	*Daemon
	eng updateEngine
	dir string
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	dir := t.TempDir()
	p := paths.Paths{ConfigDir: filepath.Join(dir, "config"), StateDir: filepath.Join(dir, "state"),
		CacheDir: filepath.Join(dir, "cache"), Socket: filepath.Join(dir, "barn.sock")}
	host, err := plugin.Open(plugin.Options{Dir: p.Plugins(), GlobalConfig: p.GlobalConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	reg, err := registry.Open(p.Registry())
	if err != nil {
		t.Fatal(err)
	}
	eng := updateEngine{&blockStopEngine{Fake: containertest.New(), target: "upd-redis-7",
		stopEntered: make(chan struct{}), releaseStop: make(chan struct{})}}
	var ce container.Engine = eng
	f := &updateFixture{eng: eng, dir: dir, Daemon: &Daemon{
		cfg:      Config{Paths: p, ServiceHosts: []string{"127.0.0.1"}},
		log:      slog.New(slog.DiscardHandler),
		plugins:  host,
		registry: reg,
		services: service.New(service.Options{Engine: ce, Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "upd"}),
	}}
	t.Cleanup(func() { f.services.Close(context.Background()) })
	if _, _, err := host.Add(f.version(t, "1.0.0")); err != nil {
		t.Fatal(err)
	}
	f.serve("7")
	if err := f.services.Up(context.Background(), "redis:7"); err != nil {
		t.Fatal(err)
	}
	return f
}

// version writes the source of redis v, whose Engine's command names v.
func (f *updateFixture) version(t *testing.T, v string) string {
	t.Helper()
	dir := filepath.Join(f.dir, "src-"+v)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"plugin.json": `{"name":"redis","version":"` + v + `","api_version":1,"engines":["redis.toml"]}`,
		"redis.toml": `
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
data_dir = "/data"
command = ["redis-server", "` + v + `"]
[[ready]]
kind = "redis-ping"
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (f *updateFixture) serve(version string) {
	f.serveServices([]recipe.Service{{Engine: "redis", Version: version}})
}

// update starts updating redis from src in the background.
func (f *updateFixture) update(ctx context.Context, src string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, _, err := f.replacePlugin(ctx, func(hooks plugin.AddHooks) (plugin.Plugin, *plugin.Plugin, error) {
			return f.plugins.AddFromWithHook(src, plugin.CatalogSource, hooks)
		})
		done <- err
	}()
	return done
}

// check fails unless redis is installed at version and every one of services
// has its manifest.
func (f *updateFixture) check(t *testing.T, version string, services ...string) {
	t.Helper()
	p, _ := f.plugins.Plugin("redis")
	if p.Version != version {
		t.Errorf("redis %s is installed, want %s", p.Version, version)
	}
	for _, name := range services {
		st, ok := f.services.Status(name)
		if want := []string{"redis-server", version}; !ok || !slices.Equal(st.Engine.Command, want) {
			t.Errorf("%s runs %v, want %v", name, st.Engine.Command, want)
		}
	}
}

// A Service registered and started during an update gets the new manifest at
// once, so the update needn't stop it, which might fail, or outlive ctx.
func TestServiceStartedDuringPluginUpdateNeedsNoStop(t *testing.T) {
	t.Parallel()
	f := newUpdateFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.update(ctx, f.version(t, "1.1.0"))
	<-f.eng.stopEntered
	f.serve("6")
	if err := f.services.Up(context.Background(), "redis:6"); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(f.eng.releaseStop)
	if err := <-done; err != nil {
		t.Fatalf("update: %v", err)
	}
	f.check(t, "1.1.0", "redis:6", "redis:7")
}

func TestCancelledPluginUpdateRollsBackEveryService(t *testing.T) {
	t.Parallel()
	f := newUpdateFixture(t)
	f.serve("8")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := f.update(ctx, f.version(t, "1.1.0"))
	<-f.eng.stopEntered
	f.serve("9") // with 1.1.0's manifest, until the update fails
	cancel()
	close(f.eng.releaseStop)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("update = %v, want it cancelled", err)
	}
	f.serve("10")
	f.check(t, "1.0.0", "redis:7", "redis:8", "redis:9", "redis:10")
}

func TestOverlappingPluginUpdatesLeaveServicesOnTheInstalledVersion(t *testing.T) {
	t.Parallel()
	f := newUpdateFixture(t)
	first := f.update(context.Background(), f.version(t, "1.1.0"))
	<-f.eng.stopEntered
	second := f.update(context.Background(), f.version(t, "1.2.0"))
	select {
	case err := <-second:
		t.Fatalf("the second update finished (%v) during the first", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.eng.releaseStop)
	for _, done := range []<-chan error{first, second} {
		if err := <-done; err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	f.check(t, "1.2.0", "redis:7")
}
