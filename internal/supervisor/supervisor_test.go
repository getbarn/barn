package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"
)

func TestReloadHelperProcess(t *testing.T) {
	port := os.Getenv("BARN_SUPERVISOR_RELOAD_PORT")
	if port == "" {
		return
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		os.Exit(2)
	}
	time.Sleep(250 * time.Millisecond)
	ln.Close()
	time.Sleep(300 * time.Millisecond)
	ln, err = net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		os.Exit(3)
	}
	defer ln.Close()
	time.Sleep(3 * time.Second)
}

func TestOutputPerGroupIsolationAndRingWraparound(t *testing.T) {
	t.Parallel()
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)), Options{})

	_, chA := s.Output("group-a", "", 0)
	_, chB := s.Output("group-b", "", 0)

	s.writeLine("group-a", "web", "hello-a")
	select {
	case <-chA:
	default:
		t.Fatal("writing to group-a did not notify group-a follower")
	}
	select {
	case <-chB:
		t.Fatal("writing to group-a spuriously woke group-b follower")
	default:
	}

	// Overflow RecentLines to verify ring wraparound with appendAfter.
	total := RecentLines + 250
	for i := range total {
		s.writeLine("group-b", "web", fmt.Sprintf("line-%d", i))
	}
	all, _ := s.Output("group-b", "web", 0)
	if len(all) != RecentLines {
		t.Fatalf("got %d lines, want %d", len(all), RecentLines)
	}
	if all[0].Text != "line-250" || all[len(all)-1].Text != fmt.Sprintf("line-%d", total-1) {
		t.Fatalf("unexpected ring bounds: first=%q last=%q", all[0].Text, all[len(all)-1].Text)
	}

	// Incremental read after the second-to-last sequence number returns only 1 line.
	after := all[len(all)-2].Seq
	delta, _ := s.Output("group-b", "web", after)
	if len(delta) != 1 || delta[0].Text != fmt.Sprintf("line-%d", total-1) {
		t.Fatalf("incremental Output = %+v, want single newest line", delta)
	}

	// Reading after the latest sequence returns 0 lines.
	none, _ := s.Output("group-b", "web", all[len(all)-1].Seq)
	if len(none) != 0 {
		t.Fatalf("Output after latest = %d lines, want 0", len(none))
	}
}

func TestReadyAddrFastPathSkipsReprobing(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	r := &run{
		port:     port,
		addr:     ln.Addr().String(),
		procDone: make(chan struct{}),
		exited:   make(chan struct{}),
		ready:    true,
		readyCh:  make(chan struct{}),
	}
	close(r.readyCh)
	p := &Process{
		spec:  Spec{Name: "web"},
		state: StateRunning,
		run:   r,
	}

	addr, ok := p.ReadyAddr()
	if !ok || addr != ln.Addr().String() {
		t.Fatalf("ReadyAddr = %q, %v; want %q, true", addr, ok, ln.Addr().String())
	}
	if got, err := p.WaitAddr(context.Background()); err != nil || got != addr {
		t.Fatalf("WaitAddr on ready run = %q, %v; want %q, nil", got, err, addr)
	}

	// InvalidateReady clears cached readiness so ReadyAddr reports false.
	p.InvalidateReady(addr)
	if _, ok := p.ReadyAddr(); ok {
		t.Fatal("ReadyAddr returned true after InvalidateReady")
	}
	if !p.Served() {
		t.Fatal("Served = false for a run that had accepted connections")
	}

	// Once procDone closes (before output drains / exited closes), ReadyAddr
	// must report false immediately and WaitAddr must fail.
	r.probeMu.Lock()
	r.ready = true
	close(r.readyCh)
	r.probeMu.Unlock()
	r.exitErr = io.EOF
	close(r.procDone)
	if _, ok := p.ReadyAddr(); ok {
		t.Fatal("ReadyAddr returned true after procDone closed")
	}
	close(r.exited)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.WaitAddr(ctx); err == nil {
		t.Fatal("WaitAddr succeeded after run exited")
	}
}

func TestWaitAddrWaitsAcrossSelfRestartingListener(t *testing.T) {
	t.Parallel()
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)), Options{})
	defer s.StopAll(context.Background())

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := fmt.Sprintf("BARN_SUPERVISOR_RELOAD_PORT={port} %q -test.run=^TestReloadHelperProcess$", exe)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := s.start("wt", Spec{Name: "web", Command: cmd, Dir: t.TempDir(), HTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := p.WaitAddr(ctx)
	if err != nil {
		t.Fatalf("initial WaitAddr: %v", err)
	}
	// Wait until the first listener closes.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c, derr := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if derr != nil {
			break
		}
		c.Close()
		time.Sleep(20 * time.Millisecond)
	}
	// WaitAddr must wait for the server to re-bind instead of returning a dead address.
	got, err := p.WaitAddr(ctx)
	if err != nil {
		t.Fatalf("WaitAddr during reload: %v", err)
	}
	c, err := net.DialTimeout("tcp", got, time.Second)
	if err != nil {
		t.Fatalf("dial after WaitAddr during reload: %v", err)
	}
	c.Close()
}

func TestWaitAddrReturnsErrStoppedOnStoppingProcess(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	r := &run{
		port:     port,
		addr:     ln.Addr().String(),
		procDone: make(chan struct{}),
		exited:   make(chan struct{}),
		ready:    true,
		readyCh:  make(chan struct{}),
	}
	close(r.readyCh)
	p := &Process{
		spec:   Spec{Name: "web"},
		state:  StateRunning,
		run:    r,
		stopCh: make(chan struct{}),
	}

	// Simulate p.stop() marking stopped while the old process still listens on
	// its TCP port during SIGTERM grace period.
	p.mu.Lock()
	p.stopped = true
	close(p.stopCh)
	p.mu.Unlock()

	if addr, ready := p.ReadyAddr(); ready {
		t.Fatalf("ReadyAddr returned (%q, true) on stopping process", addr)
	}
	if addr, err := p.WaitAddr(context.Background()); !errors.Is(err, ErrStopped) {
		t.Fatalf("WaitAddr on stopping process = (%q, %v), want ErrStopped", addr, err)
	}
}

func BenchmarkReadyAddr(b *testing.B) {
	r := &run{
		port:     25000,
		addr:     "127.0.0.1:25000",
		procDone: make(chan struct{}),
		exited:   make(chan struct{}),
		ready:    true,
		readyCh:  make(chan struct{}),
	}
	close(r.readyCh)
	p := &Process{
		spec:  Spec{Name: "web"},
		state: StateRunning,
		run:   r,
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, ok := p.ReadyAddr(); !ok {
				b.Error("not ready")
			}
		}
	})
}

func BenchmarkOutputIncrementalFullRing(b *testing.B) {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)), Options{})
	for i := range RecentLines + 50 {
		s.writeLine("wt", "web", fmt.Sprintf("line-%d", i))
	}
	lines, _ := s.Output("wt", "web", 0)
	after := lines[len(lines)-2].Seq
	b.ResetTimer()
	for b.Loop() {
		got, _ := s.Output("wt", "web", after)
		if len(got) != 1 {
			b.Fatalf("got %d lines, want 1", len(got))
		}
	}
}
