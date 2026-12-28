package container

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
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
