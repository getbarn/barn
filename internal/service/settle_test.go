package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/container/containertest"
	"github.com/getbarn/barn/internal/engine"
)

func settleRedis(t *testing.T, hostNetwork bool) *engine.Manifest {
	t.Helper()
	extra := ""
	if hostNetwork {
		extra = `host_network = true
command = ["redis-server", "--bind", "{host}", "--port", "{port}"]`
	}
	m, err := engine.Parse("redis.toml", []byte(`
name = "redis"
default_version = "7"
image = "docker.io/library/redis"
port = 6379
data_dir = "/data"
`+extra+`
[[ready]]
kind = "redis-ping"
`))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func settlePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// lateDocker is a Docker API whose /start takes effect only when release is
// closed. It answers a /stop before then with 304, as an engine that takes
// requests in any order may. With loseStart it hangs up on /start instead of
// answering.
type lateDocker struct {
	socket           string
	loseStart        bool
	entered, release chan struct{}
	started          chan struct{}

	mu      sync.Mutex
	labels  map[string]string
	running bool
	stops   int
}

func newLateDocker(t *testing.T, loseStart bool) *lateDocker {
	t.Helper()
	d := &lateDocker{socket: filepath.Join(t.TempDir(), "docker.sock"), loseStart: loseStart,
		entered: make(chan struct{}), release: make(chan struct{}), started: make(chan struct{})}
	ln, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: d}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return d
}

func (d *lateDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/"+container.APIVersion)
	switch {
	case strings.HasPrefix(path, "/images/"):
	case path == "/containers/create":
		var body struct{ Labels map[string]string }
		json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.labels = body.Labels
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": "late"})
	case strings.HasSuffix(path, "/json"):
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.labels == nil {
			http.Error(w, "no such container", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"Id":     "late",
			"Config": map[string]any{"Labels": d.labels},
			"State":  map[string]any{"Running": d.running},
			"NetworkSettings": map[string]any{"Ports": map[string]any{
				"6379/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": "19999"}},
			}},
		})
	case strings.HasSuffix(path, "/start"):
		if d.loseStart {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}
		close(d.entered)
		<-d.release
		d.mu.Lock()
		d.running = true
		d.mu.Unlock()
		close(d.started)
		if !d.loseStart {
			w.WriteHeader(http.StatusNoContent)
		}
	case strings.HasSuffix(path, "/stop"):
		d.mu.Lock()
		defer d.mu.Unlock()
		d.stops++
		if !d.running {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		d.running = false
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

// A start the engine accepted but never confirmed can take effect after Barn
// first stopped the container. It must still be stopped.
func TestUnconfirmedStartIsStoppedHoweverLate(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		loseStart bool
		// stop stops the Service, or closes m, with the start pending.
		stop func(t *testing.T, m *Manager)
	}{
		"answer lost, then closed": {true, func(t *testing.T, m *Manager) { m.Close(context.Background()) }},
		"answer lost, then down": {true, func(t *testing.T, m *Manager) {
			if err := m.Down(context.Background(), "redis:7"); err != nil {
				t.Errorf("Down: %v", err)
			}
		}},
		"closed with a short deadline": {false, func(t *testing.T, m *Manager) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			m.Close(ctx)
		}},
		"down with a short deadline, then closed": {false, func(t *testing.T, m *Manager) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if err := m.Down(ctx, "redis:7"); err == nil {
				t.Error("Down succeeded though the start may still take effect")
			}
			m.Close(context.Background())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newLateDocker(t, tc.loseStart)
			m := New(Options{Engine: container.NewDocker(d.socket), Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "settle"})
			t.Cleanup(func() { m.Close(context.Background()) })
			m.Serve(Service{Engine: settleRedis(t, false), Version: "7", Port: settlePort(t)})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			up := make(chan error, 1)
			go func() { up <- m.Up(ctx, "redis:7") }()
			<-d.entered
			if !tc.loseStart {
				cancel()
			}
			if err := <-up; err == nil {
				t.Fatal("Up succeeded without a confirmed start")
			}
			time.AfterFunc(300*time.Millisecond, func() { close(d.release) })
			tc.stop(t, m)
			<-d.started
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.running {
				t.Fatalf("the container is still running after %d stops", d.stops)
			}
		})
	}
}

func TestStartRefusedOrUnreachableIsNotUnconfirmed(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"refused", "unreachable"} {
		t.Run(name, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "docker.sock")
			if name == "refused" {
				ln, err := net.Listen("unix", sock)
				if err != nil {
					t.Fatal(err)
				}
				srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasSuffix(r.URL.Path, "/containers/create"):
						w.WriteHeader(http.StatusCreated)
						w.Write([]byte(`{"Id":"x"}`))
					case strings.HasSuffix(r.URL.Path, "/start"):
						http.Error(w, "port is taken", http.StatusInternalServerError)
					case strings.Contains(r.URL.Path, "/containers/"):
						http.Error(w, "no such container", http.StatusNotFound)
					}
				})}
				go srv.Serve(ln)
				t.Cleanup(func() { srv.Close() })
			}
			_, err := container.NewDocker(sock).Start(context.Background(), container.Spec{Name: "x", Image: "redis:7", Port: 6379})
			if err == nil {
				t.Fatal("Start succeeded")
			}
			if errors.Is(err, container.ErrStartUnconfirmed) {
				t.Fatalf("the engine's answer is known, but Start reports it unconfirmed: %v", err)
			}
		})
	}
}

// stopFailsOnce has a host network check that waits for release, and an
// engine that is unavailable for the first Stop.
type stopFailsOnce struct {
	*containertest.Fake
	entered, release chan struct{}
	stops            atomic.Int32
}

func (e *stopFailsOnce) SupportsHostNetwork(context.Context) (bool, error) {
	close(e.entered)
	<-e.release
	return true, nil
}

func (e *stopFailsOnce) Stop(ctx context.Context, name string) error {
	if e.stops.Add(1) == 1 {
		return container.ErrUnavailable
	}
	return e.Fake.Stop(ctx, name)
}

func TestUnserveWhileStartingLeavesNothingRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := &stopFailsOnce{Fake: containertest.New(), entered: make(chan struct{}), release: make(chan struct{})}
	m := New(Options{Engine: eng, Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "settle-unserve"})
	m.Serve(Service{Engine: settleRedis(t, true), Version: "7", Port: settlePort(t)})
	s, _ := m.lookup("redis:7")
	up, unserve := make(chan error, 1), make(chan error, 1)
	go func() { up <- m.Up(ctx, "redis:7") }()
	<-eng.entered
	go func() { unserve <- m.Unserve(ctx, "redis:7") }()
	for unserved := false; !unserved; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		unserved = s.unserved
		s.mu.Unlock()
	}
	close(eng.release)
	if err := <-up; err == nil {
		t.Error("Up started a Service no longer served")
	}
	<-unserve
	m.Close(ctx)
	if eng.IsRunning(s.container) {
		t.Fatalf("the container is running after Close, stops=%d", eng.stops.Load())
	}
}

// Whether a Service was active is decided once its stop has s.lifecycle, not
// before: it may have started while the stop waited.
func TestStopOfServiceStartedMeanwhileIsNotErrNotActive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := containertest.New()
	m := New(Options{Engine: eng, Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "settle-active"})
	m.Serve(Service{Engine: settleRedis(t, false), Version: "7", Port: settlePort(t)})
	t.Cleanup(func() { eng.SetUnavailable(nil); m.Close(ctx) })
	s, _ := m.lookup("redis:7")

	s.lockLifecycle()
	eng.SetUnavailable(errors.New("down"))
	stopped := make(chan error, 1)
	go func() { stopped <- s.stop(ctx, Stopped) }()
	s.mu.Lock()
	s.containerActive = true
	s.mu.Unlock()
	s.unlockLifecycle()
	if err := <-stopped; !errors.Is(err, container.ErrUnavailable) || errors.Is(err, ErrNotActive) {
		t.Fatalf("stopping an active Service = %v, want only ErrUnavailable", err)
	}
	s.mu.Lock()
	s.containerActive = false
	s.mu.Unlock()
	if err := s.stop(ctx, Stopped); !errors.Is(err, ErrNotActive) || !errors.Is(err, container.ErrUnavailable) {
		t.Fatalf("stopping an inactive Service = %v, want ErrNotActive and ErrUnavailable", err)
	}
}

// waitForStart waits until s has asked the engine to start its container.
func waitForStart(s *managed) {
	for started := false; !started; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		started = s.startOp != nil
		s.mu.Unlock()
	}
}

func TestInterruptedDirectDownRestoresWakeUpListener(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := containertest.New()
	release := eng.HoldStarts()
	defer release()
	port := settlePort(t)
	m := New(Options{Engine: eng, Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "settle-direct", Proxy: func() bool { return false }})
	t.Cleanup(func() { m.Close(ctx) })
	m.Serve(Service{Engine: settleRedis(t, true), Version: "7", Port: port})
	s, _ := m.lookup("redis:7")
	upCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	up := make(chan error, 1)
	go func() { up <- m.Up(upCtx, "redis:7") }()
	waitForStart(s)
	cancel()
	<-up
	downCtx, cancelDown := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelDown()
	m.Down(downCtx, "redis:7")
	s.mu.Lock()
	listening := s.primaryLn != nil
	s.mu.Unlock()
	if !listening {
		t.Fatal("nothing listens on the Service's port after an interrupted Down")
	}
}

func TestCloseIsNotHeldUpByAWaitingUp(t *testing.T) {
	t.Parallel()
	eng := containertest.New()
	release := eng.HoldStarts()
	defer release()
	m := New(Options{Engine: eng, Clock: clock.Real(), Hosts: []string{"127.0.0.1"}, Prefix: "settle-close", StartTimeout: 30 * time.Second})
	m.Serve(Service{Engine: settleRedis(t, false), Version: "7", Port: settlePort(t)})
	s, _ := m.lookup("redis:7")
	up := make(chan error, 1)
	go func() { up <- m.Up(context.Background(), "redis:7") }()
	waitForStart(s)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	m.Close(ctx)
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("Close took %s with a 200ms deadline", took)
	}
	if err := <-up; err == nil {
		t.Fatal("Up succeeded on a closed Manager")
	}
}
