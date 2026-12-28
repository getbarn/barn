package container

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func makeDemuxPayload(frames int, size int) []byte {
	var buf bytes.Buffer
	chunk := bytes.Repeat([]byte("a"), size)
	for i := range frames {
		var hdr [8]byte
		if i%2 == 0 {
			hdr[0] = 1
		} else {
			hdr[0] = 2
		}
		binary.BigEndian.PutUint32(hdr[4:], uint32(size))
		buf.Write(hdr[:])
		buf.Write(chunk)
	}
	return buf.Bytes()
}

func TestDemux(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	writeFrame := func(stream byte, data string) {
		var hdr [8]byte
		hdr[0] = stream
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(data)))
		buf.Write(hdr[:])
		buf.WriteString(data)
	}
	writeFrame(1, "hello ")
	writeFrame(2, "warn ")
	writeFrame(3, "ignored")
	writeFrame(1, "world")
	writeFrame(2, "err")

	var out Output
	if err := demux(&buf, &out); err != nil {
		t.Fatalf("demux: %v", err)
	}
	if string(out.Stdout) != "hello world" {
		t.Fatalf("stdout = %q, want %q", out.Stdout, "hello world")
	}
	if string(out.Stderr) != "warn err" {
		t.Fatalf("stderr = %q, want %q", out.Stderr, "warn err")
	}
}

func TestDemuxTruncatedHugeFrame(t *testing.T) {
	t.Parallel()
	// Frame header claims 2 GiB payload, but only 5 bytes follow: demux must
	// fail with ErrUnexpectedEOF without pre-allocating 2 GiB.
	var hdr [8]byte
	hdr[0] = 1
	binary.BigEndian.PutUint32(hdr[4:], 1<<31)
	var buf bytes.Buffer
	buf.Write(hdr[:])
	buf.WriteString("short")
	var out Output
	if err := demux(&buf, &out); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("demux error = %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestSupportsHostNetworkInfo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		goos string
		info engineInfo
		ver  engineVersion
		want bool
	}{
		{
			name: "linux rootless podman 6.2",
			goos: "linux",
			info: engineInfo{OperatingSystem: "fedora", OSType: "linux", ServerVersion: "6.2.1", SecurityOptions: []string{"name=rootless"}},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Podman Engine"}}},
			want: true,
		},
		{
			name: "linux rootful docker",
			goos: "linux",
			info: engineInfo{OperatingSystem: "Ubuntu 24.04", OSType: "linux", ServerVersion: "27.5.1"},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Engine"}}},
			want: true,
		},
		{
			name: "linux rootless docker 28.1",
			goos: "linux",
			info: engineInfo{OperatingSystem: "Ubuntu 24.04", OSType: "linux", ServerVersion: "28.1.0", SecurityOptions: []string{"name=rootless"}},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Engine"}}},
			want: false,
		},
		{
			name: "linux rootless docker 29.5",
			goos: "linux",
			info: engineInfo{OperatingSystem: "Ubuntu 24.04", OSType: "linux", ServerVersion: "29.5.0", SecurityOptions: []string{"name=rootless"}},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Engine"}}},
			want: true,
		},
		{
			name: "linux docker userns-remap",
			goos: "linux",
			info: engineInfo{OperatingSystem: "Ubuntu 24.04", OSType: "linux", ServerVersion: "28.1.0", SecurityOptions: []string{"name=seccomp", "name=userns"}},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Engine"}}},
			want: false,
		},
		{
			name: "wsl2 docker desktop",
			goos: "linux",
			info: engineInfo{OperatingSystem: "Docker Desktop", OSType: "linux", ServerVersion: "28.0.0"},
			ver: engineVersion{Components: []struct {
				Name string `json:"Name"`
			}{{Name: "Engine"}}},
			want: false,
		},
		{
			name: "macos docker desktop",
			goos: "darwin",
			info: engineInfo{OperatingSystem: "Docker Desktop", OSType: "linux", ServerVersion: "28.0.0"},
			want: false,
		},
	}
	for _, tc := range cases {
		if got := supportsHostNetworkInfo(tc.goos, tc.info, tc.ver); got != tc.want {
			t.Errorf("%s: supportsHostNetworkInfo = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSpecFingerprintIncludesVolumeTarget(t *testing.T) {
	t.Parallel()
	a := Spec{Image: "postgres:18", Volume: "v", VolumeTarget: "/var/lib/postgresql/data"}
	b := Spec{Image: "postgres:18", Volume: "v", VolumeTarget: "/var/lib/postgresql/18/docker"}
	if specFingerprint(a) == specFingerprint(b) {
		t.Fatal("specFingerprint ignored VolumeTarget change")
	}
}

func startMockDockerSocket(t *testing.T, handler http.Handler) *Docker {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(ln)
	t.Cleanup(func() {
		srv.Close()
		ln.Close()
	})
	return NewDocker(sock)
}

func TestDockerSupportsHostNetworkDoesNotCacheErrors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-only host network check")
	}
	t.Parallel()
	var verCalls atomic.Int32
	d := startMockDockerSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/info"):
			json.NewEncoder(w).Encode(engineInfo{
				OperatingSystem: "fedora",
				OSType:          "linux",
				ServerVersion:   "6.2.1",
				SecurityOptions: []string{"name=rootless"},
			})
		case strings.HasSuffix(r.URL.Path, "/version"):
			if verCalls.Add(1) == 1 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"Components": []map[string]string{{"Name": "Podman Engine"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))

	// First call hits a transient /version failure: must return error and NOT
	// poison the cache as bridge-only.
	if ok, err := d.SupportsHostNetwork(context.Background()); err == nil || ok {
		t.Fatalf("first SupportsHostNetwork = (%v, %v), want (false, err)", ok, err)
	}
	// Second call succeeds and caches true for Podman.
	if ok, err := d.SupportsHostNetwork(context.Background()); err != nil || !ok {
		t.Fatalf("second SupportsHostNetwork = (%v, %v), want (true, nil)", ok, err)
	}
	// Third call uses cached result without re-querying /version.
	before := verCalls.Load()
	if ok, err := d.SupportsHostNetwork(context.Background()); err != nil || !ok {
		t.Fatalf("cached SupportsHostNetwork = (%v, %v), want (true, nil)", ok, err)
	}
	if verCalls.Load() != before {
		t.Fatalf("/version called %d times, want %d (cached)", verCalls.Load(), before)
	}
}

func TestDockerStartConflictValidatesSpecAndOwnership(t *testing.T) {
	t.Parallel()
	spec := Spec{
		Name:         "barn-redis-7",
		Image:        "docker.io/library/redis:7",
		Labels:       map[string]string{"dev.getbarn.service": "redis:7"},
		Port:         6379,
		NetworkMode:  "host",
		Host:         "127.0.0.1",
		HostPort:     19555,
		Volume:       "barn-redis-7",
		VolumeTarget: "/data",
	}

	t.Run("mismatched barn container on 409 is recreated by ID", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var createdCount int
		var deletedIDs []string
		var startedIDs []string
		var curID string
		var curLabels map[string]string
		var curRunning bool

		d := startMockDockerSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			p := strings.TrimPrefix(r.URL.Path, "/"+APIVersion)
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
					"Config": map[string]any{"Image": spec.Image, "Labels": curLabels},
					"State":  map[string]any{"Running": curRunning},
				})
			case r.Method == http.MethodPost && p == "/containers/create":
				createdCount++
				if createdCount == 1 {
					// Simulate race: another Barn container with a DIFFERENT spec fingerprint exists.
					curID = "stale-id-111"
					curLabels = map[string]string{
						"dev.getbarn.service":    "redis:7",
						imageLabel:               spec.Image,
						specLabel:                "outdated-fingerprint",
						portLabelPrefix + "6379": "127.0.0.1:19999",
					}
					curRunning = false
					http.Error(w, "conflict", http.StatusConflict)
					return
				}
				curID = "fresh-id-222"
				curLabels = map[string]string{
					"dev.getbarn.service":    "redis:7",
					imageLabel:               spec.Image,
					specLabel:                specFingerprint(spec),
					portLabelPrefix + "6379": "127.0.0.1:19555",
				}
				curRunning = false
				w.WriteHeader(http.StatusCreated)
				json.NewEncoder(w).Encode(map[string]string{"Id": curID})
			case r.Method == http.MethodDelete && strings.HasPrefix(p, "/containers/"):
				id := strings.TrimPrefix(p, "/containers/")
				deletedIDs = append(deletedIDs, id)
				if id == curID {
					curID = ""
				}
				w.WriteHeader(http.StatusNoContent)
			case r.Method == http.MethodPost && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/start"):
				id := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/start")
				startedIDs = append(startedIDs, id)
				curRunning = true
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))

		id, addr, err := d.StartVerified(context.Background(), spec)
		if err != nil {
			t.Fatalf("StartVerified: %v", err)
		}
		if id != "fresh-id-222" || addr != "127.0.0.1:19555" {
			t.Fatalf("StartVerified = (%q, %q), want (fresh-id-222, 127.0.0.1:19555)", id, addr)
		}
		if len(deletedIDs) != 1 || deletedIDs[0] != "stale-id-111" {
			t.Fatalf("deleted IDs = %v, want [stale-id-111]", deletedIDs)
		}
		if len(startedIDs) != 1 || startedIDs[0] != "fresh-id-222" {
			t.Fatalf("started IDs = %v, want [fresh-id-222]", startedIDs)
		}
	})
}

func TestDockerExecVerifiedRejectsForeignReplacementAndBindsToID(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	curID := "barn-id-aaa"
	curLabels := map[string]string{
		"dev.getbarn.service": "postgres:18",
		imageLabel:            "docker.io/library/postgres:18",
	}
	var execTargets []string

	d := startMockDockerSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/"+APIVersion)
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/json"):
			json.NewEncoder(w).Encode(map[string]any{
				"Id":     curID,
				"Config": map[string]any{"Image": "docker.io/library/postgres:18", "Labels": curLabels},
				"State":  map[string]any{"Running": true},
			})
		case r.Method == http.MethodPost && strings.HasPrefix(p, "/containers/") && strings.HasSuffix(p, "/exec"):
			target := strings.TrimSuffix(strings.TrimPrefix(p, "/containers/"), "/exec")
			execTargets = append(execTargets, target)
			json.NewEncoder(w).Encode(map[string]string{"Id": "exec-1"})
		case r.Method == http.MethodPost && p == "/exec/exec-1/start":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && p == "/exec/exec-1/json":
			json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": 0})
		default:
			http.NotFound(w, r)
		}
	}))

	// 1. Verified container executes bound to exact ID (not container name).
	if _, err := d.ExecVerified(context.Background(), "barn-postgres-18", "barn-id-aaa", "postgres:18", []string{"psql"}); err != nil {
		t.Fatalf("ExecVerified on valid container: %v", err)
	}
	if len(execTargets) != 1 || execTargets[0] != "barn-id-aaa" {
		t.Fatalf("exec targets = %v, want [barn-id-aaa]", execTargets)
	}

	// 2. Replaced with a different Barn container ID: returns ErrNotRunning without running exec.
	mu.Lock()
	curID = "barn-id-bbb"
	mu.Unlock()
	if _, err := d.ExecVerified(context.Background(), "barn-postgres-18", "barn-id-aaa", "postgres:18", []string{"psql"}); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("ExecVerified on rotated ID = %v, want ErrNotRunning", err)
	}
	if len(execTargets) != 1 {
		t.Fatalf("exec ran on rotated ID: targets=%v", execTargets)
	}

	// 3. Replaced with a foreign (non-Barn) container: refused with non-ErrNotRunning ownership error.
	mu.Lock()
	curID = "foreign-id-ccc"
	curLabels = map[string]string{}
	mu.Unlock()
	_, err := d.ExecVerified(context.Background(), "barn-postgres-18", "barn-id-aaa", "postgres:18", []string{"psql"})
	if err == nil || errors.Is(err, ErrNotRunning) {
		t.Fatalf("ExecVerified on foreign container = %v, want non-ErrNotRunning ownership error", err)
	}
	if len(execTargets) != 1 {
		t.Fatalf("exec ran on foreign container: targets=%v", execTargets)
	}
}

func BenchmarkDemux(b *testing.B) {
	payload := makeDemuxPayload(200, 128)
	b.ResetTimer()
	for b.Loop() {
		var out Output
		if err := demux(bytes.NewReader(payload), &out); err != nil {
			b.Fatal(err)
		}
	}
}
