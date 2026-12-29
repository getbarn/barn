package supervisor

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestOwnGroupHelperProcess stands in for Laravel's `artisan serve` with
// several workers: "command" starts "server" in a process group of its own,
// which starts "worker" and then listens.
func TestOwnGroupHelperProcess(t *testing.T) {
	role := os.Getenv("BARN_SUPERVISOR_OWN_GROUP")
	if role == "" {
		return
	}
	switch os.Getenv("BARN_SUPERVISOR_ON_TERM") {
	case "ignore":
		signal.Ignore(syscall.SIGTERM)
	case "cleanup":
		if role == "server" {
			term := make(chan os.Signal, 1)
			signal.Notify(term, syscall.SIGTERM)
			go func() {
				<-term
				time.Sleep(200 * time.Millisecond)
				os.WriteFile("cleaned-up", nil, 0o644)
				os.Exit(0)
			}()
		}
	}
	start := func(role string, ownGroup bool) {
		cmd := exec.Command(os.Args[0], os.Args[1:]...)
		cmd.Env = append(os.Environ(), "BARN_SUPERVISOR_OWN_GROUP="+role)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: ownGroup}
		if err := cmd.Start(); err != nil {
			os.Exit(2)
		}
	}
	switch role {
	case "command":
		start("server", true)
	case "server":
		start("worker", false)
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", os.Getenv("PORT")))
		if err != nil {
			os.Exit(2)
		}
		defer ln.Close()
	}
	time.Sleep(20 * time.Second)
	os.Exit(0)
}

// startOwnGroup starts the stand-in under a shell that stays the session
// leader, waits until it is ready, and returns its session.
func startOwnGroup(t *testing.T, onTerm string) (p *Process, sid int, dir string) {
	t.Helper()
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)), Options{})
	t.Cleanup(func() { s.StopAll(context.Background()) })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	p, err = s.start("wt", Spec{Name: "web", HTTP: true, Dir: dir, Command: fmt.Sprintf(
		"BARN_SUPERVISOR_ON_TERM=%s BARN_SUPERVISOR_OWN_GROUP=command %q -test.run='^TestOwnGroupHelperProcess$'; exit 1", onTerm, exe)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.WaitAddr(ctx); err != nil {
		t.Fatalf("never became ready: %v", err)
	}
	p.mu.Lock()
	sid = p.run.cmd.Process.Pid
	p.mu.Unlock()
	pids, err := sessionPIDs(sid)
	if err != nil || len(pids) != 4 {
		t.Fatalf("session has processes %v (%v), want the shell, command, server and worker", pids, err)
	}
	// Whatever the code under test does, leave nothing behind.
	t.Cleanup(func() {
		for _, pid := range pids {
			if inSession(pid, sid) {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return p, sid, dir
}

func wantSessionEmpty(t *testing.T, sid int) {
	t.Helper()
	if pids, err := sessionPIDs(sid); err != nil || len(pids) != 0 {
		t.Fatalf("processes %v still running (%v)", pids, err)
	}
}

func TestStopStopsAServerInItsOwnProcessGroup(t *testing.T) {
	t.Parallel()
	p, sid, _ := startOwnGroup(t, "")
	start := time.Now()
	p.stop(context.Background())
	wantSessionEmpty(t, sid)
	if took := time.Since(start); took >= StopTimeout {
		t.Fatalf("stopping took %s, so it was killed rather than terminated", took)
	}
}

func TestStopLetsAServerCleanUpAfterTheShellHasExited(t *testing.T) {
	t.Parallel()
	p, sid, dir := startOwnGroup(t, "cleanup")
	p.stop(context.Background())
	wantSessionEmpty(t, sid)
	if _, err := os.Stat(filepath.Join(dir, "cleaned-up")); err != nil {
		t.Fatalf("the server was killed before it cleaned up: %v", err)
	}
}

func TestStopKillsAServerThatIgnoresSIGTERM(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]time.Duration{"after StopTimeout": time.Minute, "when ctx is done": 100 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, sid, _ := startOwnGroup(t, "ignore")
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			p.stop(ctx)
			wantSessionEmpty(t, sid)
		})
	}
}

func TestACrashLeavesNothingRunning(t *testing.T) {
	t.Parallel()
	p, sid, _ := startOwnGroup(t, "")
	if err := syscall.Kill(sid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for p.State() != StateRestarting {
		if time.Now().After(deadline) {
			t.Fatal("state " + strconv.Quote(fmt.Sprint(p.State())) + ", want restarting")
		}
		time.Sleep(5 * time.Millisecond)
	}
	wantSessionEmpty(t, sid)
}
