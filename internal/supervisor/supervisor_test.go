package supervisor

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"
)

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
		port:    port,
		addr:    ln.Addr().String(),
		exited:  make(chan struct{}),
		readyCh: make(chan struct{}),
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

	// Once exited, ReadyAddr must report false and WaitAddr must fail immediately.
	r.exitErr = io.EOF
	close(r.exited)
	if _, ok := p.ReadyAddr(); ok {
		t.Fatal("ReadyAddr returned true after run exited")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := p.WaitAddr(ctx); err == nil {
		t.Fatal("WaitAddr succeeded after run exited")
	}
}

func BenchmarkReadyAddr(b *testing.B) {
	r := &run{
		port:    25000,
		addr:    "127.0.0.1:25000",
		exited:  make(chan struct{}),
		readyCh: make(chan struct{}),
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
