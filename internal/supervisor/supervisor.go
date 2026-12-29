// Package supervisor is the Process Supervisor: it starts and stops the
// Processes of each Worktree, picking a fresh free loopback port for every
// HTTP Process on every start and passing it through `{port}` in the command
// and the PORT env var.
//
// A Process that exits without being stopped has crashed: it is restarted
// with backoff, and marked failed if it keeps crashing (see MaxCrashes). The
// backoff is timed by the injected clock.
//
// Each Process's output (stdout and stderr together) is kept: the most recent
// lines in memory (see Output), and all of it in a rotating log file.
//
// Processes are started one at a time (Start) and stopped one at a time
// (Stop) or together (StopGroup, StopAll); Start Modes are the daemon's
// business.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getbarn/barn/internal/clock"
)

// Spec says how to run one Process.
type Spec struct {
	Name string
	// Command is run with `sh -c`, after every `{port}` is replaced.
	Command string
	// HTTP Processes get a port; others don't, and their `{port}` is left
	// as it is.
	HTTP bool
	// Dir is the working directory, normally the Worktree's.
	Dir string
	// LogFile is where all of the Process's output is written (appended,
	// and rotated as it grows). Empty means output is only kept in memory.
	LogFile string
	// Env is the environment the command runs with, plus PORT for an HTTP
	// Process. Nil means
	// the Supervisor's own.
	Env []string
	// Notes are written to the Process's output, each prefixed "barn: ",
	// once before it first starts (such as Runtime warnings).
	Notes []string
}

// StopTimeout is how long a Process gets to exit after SIGTERM before its
// session is killed.
const StopTimeout = 5 * time.Second

// Supervisor runs Processes in groups, one group per Worktree. It is safe for
// concurrent use.
type Supervisor struct {
	log   *slog.Logger
	clock clock.Clock
	opts  Options

	mu sync.Mutex
	// groups is group → Process name → Process. A group's map is never
	// changed once it is in groups (Start and Stop replace it), so readers
	// may use it after unlocking mu.
	groups map[string]map[string]*Process

	outMu   sync.RWMutex
	seq     atomic.Uint64           // number of the last line written
	outputs map[string]*groupOutput // group → its Processes' outputs & notifier
	readers sync.WaitGroup          // goroutines copying Process output
}

// Options tune a Supervisor. The zero value is the defaults.
type Options struct {
	// Clock times crash backoff. Defaults to the real clock.
	Clock clock.Clock
	// LogMaxBytes is the size a log file is rotated at (DefaultLogMaxBytes
	// if 0), and LogBackups how many rotated files are kept
	// (DefaultLogBackups if 0).
	LogMaxBytes int64
	LogBackups  int
	// OnEvent, if set, is told every time a Process starts (including
	// after a crash), is stopped, or crashes. It is called with the
	// Process locked, in the order things happen, so it must return
	// quickly and must not call the Supervisor.
	OnEvent func(Event)
}

// EventKind is what happened to a Process, for Options.OnEvent.
type EventKind string

const (
	// Started: its command started, on Event.Port for an HTTP Process.
	Started EventKind = "started"
	// Stopped: it was stopped while running or waiting to restart.
	Stopped EventKind = "stopped"
	// Crashed: it exited without being stopped, or couldn't be restarted.
	Crashed EventKind = "crashed"
)

// Event is something that happened to a Process.
type Event struct {
	Kind EventKind
	// Group and Process say which Process.
	Group, Process string
	// Command is its latest run's command, with {port} replaced, and Port
	// that run's port (0 for a Process that isn't HTTP).
	Command string
	Port    int
	// Exit is how it crashed, such as "exit status 1", and Failed is true
	// when it won't be restarted (see MaxCrashes); both only for Crashed.
	Exit   string
	Failed bool
}

// New returns a Supervisor that logs to log.
func New(log *slog.Logger, opts Options) *Supervisor {
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.LogMaxBytes == 0 {
		opts.LogMaxBytes = DefaultLogMaxBytes
	}
	if opts.LogBackups == 0 {
		opts.LogBackups = DefaultLogBackups
	}
	return &Supervisor{
		log:     log,
		clock:   opts.Clock,
		opts:    opts,
		groups:  map[string]map[string]*Process{},
		outputs: map[string]*groupOutput{},
	}
}

// Start starts one Process in group, first stopping a Process of the same
// name if the group has one. The rest of the group is left alone.
func (s *Supervisor) Start(ctx context.Context, group string, spec Spec) error {
	s.Stop(ctx, group, spec.Name)
	p, err := s.start(group, spec)
	if err != nil {
		return err
	}
	s.mu.Lock()
	procs := maps.Clone(s.groups[group])
	if procs == nil {
		procs = map[string]*Process{}
	}
	// A Start of the same Process that ran at the same time may have stored
	// its Process meanwhile. Stop it rather than lose track of it: nothing
	// else would ever stop it.
	replaced := procs[spec.Name]
	procs[spec.Name] = p
	s.groups[group] = procs
	s.mu.Unlock()
	if replaced != nil {
		replaced.stop(ctx)
	}
	return nil
}

// Stop stops Process name of group, if it has one, and waits for it to
// exit. Its output is kept.
func (s *Supervisor) Stop(ctx context.Context, group, name string) {
	s.mu.Lock()
	p := s.groups[group][name]
	if p != nil {
		procs := maps.Clone(s.groups[group])
		delete(procs, name)
		if len(procs) == 0 {
			delete(s.groups, group)
		} else {
			s.groups[group] = procs
		}
	}
	s.mu.Unlock()
	if p != nil {
		p.stop(ctx)
	}
}

// Process returns Process name in group, if the group is running.
func (s *Supervisor) Process(group, name string) (*Process, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.groups[group][name]
	return p, ok
}

// Status is a Process's name and what it is doing.
type Status struct {
	Name  string
	State State
}

// Processes returns the status of every Process in group, sorted by name.
func (s *Supervisor) Processes(group string) []Status {
	s.mu.Lock()
	procs := s.groups[group]
	s.mu.Unlock()
	var list []Status
	for _, name := range slices.Sorted(maps.Keys(procs)) {
		list = append(list, procs[name].status())
	}
	return list
}

// StopGroup stops every Process in group and waits for them to exit.
func (s *Supervisor) StopGroup(ctx context.Context, group string) {
	s.mu.Lock()
	procs := s.groups[group]
	delete(s.groups, group)
	s.mu.Unlock()
	stopAll(ctx, procs)
}

// StopAll stops every Process in every group and closes their log files.
func (s *Supervisor) StopAll(ctx context.Context) {
	s.mu.Lock()
	groups := s.groups
	s.groups = map[string]map[string]*Process{}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, procs := range groups {
		wg.Go(func() { stopAll(ctx, procs) })
	}
	wg.Wait()
	// The last output of the stopped Processes may still be on its way.
	readersDone := make(chan struct{})
	go func() { s.readers.Wait(); close(readersDone) }()
	select {
	case <-readersDone:
	case <-ctx.Done():
	}
	s.closeLogFiles()
}

func stopAll(ctx context.Context, procs map[string]*Process) {
	var wg sync.WaitGroup
	for _, p := range procs {
		wg.Go(func() { p.stop(ctx) })
	}
	wg.Wait()
}

// Crash policy. A Process that exits without being stopped has crashed. It is
// restarted after a backoff that doubles with each crash within CrashWindow
// (1s, 2s, 4s, 8s), and once it has crashed MaxCrashes times within
// CrashWindow it is marked failed and left alone until it's started again.
const (
	MaxCrashes   = 5
	CrashWindow  = 2 * time.Minute
	firstBackoff = time.Second
	maxBackoff   = 30 * time.Second
)

// backoff is how long to wait before restarting after the nth crash within
// CrashWindow.
func backoff(n int) time.Duration {
	return min(firstBackoff<<(n-1), maxBackoff)
}

// State is what a Process is doing.
type State string

const (
	// StateRunning: its command is running. It may not accept connections
	// yet.
	StateRunning State = "running"
	// StateRestarting: it crashed and is waiting out its backoff.
	StateRestarting State = "restarting"
	// StateFailed: it crashed MaxCrashes times within CrashWindow and won't
	// be restarted.
	StateFailed State = "failed"
	// StateStopped: it was stopped.
	StateStopped State = "stopped"
)

// ErrStopped is returned by WaitAddr when the Process has been stopped (or is
// stopping), telling callers such as the proxy Router to re-resolve any
// replacement Process instead of forwarding to the dying run.
var ErrStopped = errors.New("Process was stopped")

// Process is one supervised Process. It keeps its identity across crash
// restarts; each start of its command is a run.
type Process struct {
	s     *Supervisor
	group string
	spec  Spec
	log   *slog.Logger

	mu      sync.Mutex
	state   State
	run     *run        // the current run; nil unless running
	port    int         // the latest run's port
	command string      // the latest run's command, with {port} replaced
	crashes []time.Time // when it crashed, within the last CrashWindow
	timer   clock.Timer // the pending restart, if any
	stopped bool        // stop was called; nothing restarts it any more
	stopCh  chan struct{}
}

// run is one start of a Process's command.
type run struct {
	port int
	addr string
	cmd  *exec.Cmd

	procDone chan struct{} // closed immediately when cmd.Wait returns, before port release
	exited   chan struct{} // closed once it has exited and its output is read
	exitErr  error         // why it exited; read only after exited is closed

	probeMu sync.Mutex
	ready   bool
	// served is set once ready has been cleared: it was true before.
	served      bool
	readyCh     chan struct{} // closed while ready is true; replaced on InvalidateReady
	waiters     int
	probeGen    uint64
	probeCancel context.CancelFunc
}

func (s *Supervisor) start(group string, spec Spec) (*Process, error) {
	p := &Process{
		s:      s,
		group:  group,
		spec:   spec,
		log:    s.log.With("group", group, "process", spec.Name),
		stopCh: make(chan struct{}),
	}
	_, o := s.ensureOutput(group, spec.Name)
	o.setFile(spec.LogFile, s.opts)
	for _, note := range spec.Notes {
		s.writeLine(group, spec.Name, "barn: "+note)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.startRun(); err != nil {
		return nil, err
	}
	return p, nil
}

// startRun starts the Process's command on a fresh port. The caller holds
// p.mu.
func (p *Process) startRun() error {
	spec := p.spec
	var port int
	command, env := spec.Command, spec.Env
	if env == nil {
		env = os.Environ()
	}
	env = slices.Clone(env)
	if spec.HTTP {
		var err error
		port, err = freePort()
		if err != nil {
			return fmt.Errorf("picking a port for Process %q: %w", spec.Name, err)
		}
		command = strings.ReplaceAll(spec.Command, "{port}", strconv.Itoa(port))
		env = append(env, "PORT="+strconv.Itoa(port))
	}
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = spec.Dir
	cmd.Env = env
	// Stdout and stderr share one pipe we create ourselves (rather than
	// exec's copying goroutines), so Wait doesn't depend on grandchildren
	// closing it.
	outR, outW, err := os.Pipe()
	if err != nil {
		releasePort(port)
		return fmt.Errorf("starting Process %q: %w", spec.Name, err)
	}
	cmd.Stdout, cmd.Stderr = outW, outW
	// Its own session, so stopping it also stops whatever the shell started,
	// including what moved to a process group of its own (see session.go).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = cmd.Start()
	outW.Close()
	if err != nil {
		outR.Close()
		releasePort(port)
		return fmt.Errorf("starting Process %q: %w", spec.Name, err)
	}
	var addr string
	if port != 0 {
		addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}
	r := &run{port: port, addr: addr, cmd: cmd, procDone: make(chan struct{}), exited: make(chan struct{}), readyCh: make(chan struct{})}
	outputRead := make(chan struct{})
	p.s.readers.Go(func() {
		defer close(outputRead)
		defer outR.Close()
		p.s.copyOutput(p.group, spec.Name, outR)
	})
	go p.wait(r, outputRead)
	p.run, p.port, p.command, p.state = r, port, command, StateRunning
	p.log.Info("process started", "port", port, "command", command)
	p.emit(Started, "")
	return nil
}

// wait waits for run r to exit, then restarts the Process or marks it failed
// unless it was stopped.
func (p *Process) wait(r *run, outputRead <-chan struct{}) {
	r.exitErr = r.cmd.Wait()
	// Mark process terminated before releasing its port so ReadyAddr never
	// hands out an address whose port is already free for reuse.
	close(r.procDone)
	releasePort(r.port)
	// What a crashed command leaves running would hold its port, and pile up
	// with every restart. When it is being stopped, stop gives them time to
	// exit first.
	p.mu.Lock()
	stopped := p.stopped
	p.mu.Unlock()
	if !stopped {
		p.killSession(r)
	}
	// Its last output goes in before anything reports the exit. A
	// grandchild still holding the pipe can't hold this up for long.
	select {
	case <-outputRead:
	case <-time.After(time.Second):
	}
	close(r.exited)
	p.log.Info("process exited", "err", r.exitErr)

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.run == r {
		p.run = nil
	}
	if p.stopped {
		p.state = StateStopped
		return
	}
	status := "exit status 0"
	if r.exitErr != nil {
		status = r.exitErr.Error()
	}
	p.crashed("exited ("+status+")", status)
}

// crashed records a crash, what happened, then schedules a restart or marks
// the Process failed. exit is how it crashed, for OnEvent. The caller holds
// p.mu.
func (p *Process) crashed(what, exit string) {
	defer func() { p.emit(Crashed, exit) }()
	now := p.s.clock.Now()
	p.crashes = slices.DeleteFunc(p.crashes, func(t time.Time) bool { return !t.After(now.Add(-CrashWindow)) })
	p.crashes = append(p.crashes, now)
	if len(p.crashes) >= MaxCrashes {
		p.state = StateFailed
		p.note("%s and has crashed %d times within %g minutes, so it won't be restarted "+
			"until `barn up` or `barn restart`", what, len(p.crashes), CrashWindow.Minutes())
		return
	}
	delay := backoff(len(p.crashes))
	p.state = StateRestarting
	p.note("%s; restarting in %s", what, delay)
	p.timer = p.s.clock.AfterFunc(delay, p.restart)
}

// restart starts the Process again after its backoff.
func (p *Process) restart() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.state != StateRestarting {
		return
	}
	p.timer = nil
	if err := p.startRun(); err != nil {
		p.crashed(fmt.Sprintf("could not be restarted (%v)", err), err.Error())
	}
}

// emit tells Options.OnEvent that kind happened to the Process. The caller
// holds p.mu.
func (p *Process) emit(kind EventKind, exit string) {
	if p.s.opts.OnEvent == nil {
		return
	}
	p.s.opts.OnEvent(Event{Kind: kind, Group: p.group, Process: p.spec.Name, Command: p.command, Port: p.port,
		Exit: exit, Failed: p.state == StateFailed})
}

// emitStopped tells Options.OnEvent the Process was stopped, once it has
// exited.
func (p *Process) emitStopped() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.emit(Stopped, "")
}

// note adds a line from Barn itself to the Process's output.
func (p *Process) note(format string, args ...any) {
	p.s.writeLine(p.group, p.spec.Name, fmt.Sprintf("barn: Process %q ", p.spec.Name)+fmt.Sprintf(format, args...))
}

// State is what the Process is doing.
func (p *Process) State() State {
	return p.status().State
}

func (p *Process) status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Status{Name: p.spec.Name, State: p.state}
}

// Addr is the loopback address the Process was last told to listen on.
func (p *Process) Addr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(p.port))
}

// Command is the command the Process was last started with, as run.
func (p *Process) Command() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.command
}

// ReadyAddr returns the loopback address of the Process's current run if it
// is running, already verified ready, and hasn't stopped or exited. This is
// the zero-allocation fast path for requests to an already-started Process.
func (p *Process) ReadyAddr() (string, bool) {
	p.mu.Lock()
	r, state, stopped := p.run, p.state, p.stopped
	p.mu.Unlock()
	if stopped || state != StateRunning || r == nil {
		return "", false
	}
	select {
	case <-r.procDone:
		return "", false
	default:
	}
	r.probeMu.Lock()
	ready := r.ready
	r.probeMu.Unlock()
	if !ready {
		return "", false
	}
	p.mu.Lock()
	stillCurrent := !p.stopped && p.state == StateRunning && p.run == r
	p.mu.Unlock()
	if !stillCurrent {
		return "", false
	}
	select {
	case <-r.procDone:
		return "", false
	default:
		return r.addr, true
	}
}

// InvalidateReady clears the cached readiness of the current run if it is
// serving addr, forcing subsequent requests to probe until the server accepts
// connections again (e.g. after an in-process dev server reload).
func (p *Process) InvalidateReady(addr string) {
	p.mu.Lock()
	r := p.run
	p.mu.Unlock()
	if r == nil || (addr != "" && r.addr != addr) {
		return
	}
	r.probeMu.Lock()
	if r.ready {
		r.ready, r.served = false, true
		r.readyCh = make(chan struct{})
	}
	r.probeMu.Unlock()
}

// Served reports whether the current run has accepted connections before. If
// it doesn't now, it is a server restarting itself, not one still booting.
func (p *Process) Served() bool {
	p.mu.Lock()
	r := p.run
	p.mu.Unlock()
	if r == nil {
		return false
	}
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	return r.ready || r.served
}

// WaitUp waits until the Process accepts TCP connections on its port: it
// (or something it started) listens on the port and a connection to it
// succeeds (see listening for why both). It fails if the Process exits
// first, isn't running, or ctx is done.
func (p *Process) WaitUp(ctx context.Context) error {
	_, err := p.WaitAddr(ctx)
	return err
}

// WaitAddr waits until the Process accepts TCP connections on its port (see
// WaitUp) and returns the loopback address of the ready run. If the run was
// previously marked ready, WaitAddr verifies the socket still accepts
// connections and re-probes if a self-restarting dev server temporarily
// closed its listening socket. Returns ErrStopped if the Process is stopping
// or stopped so callers never route to a dying run.
func (p *Process) WaitAddr(ctx context.Context) (string, error) {
	for {
		p.mu.Lock()
		r, state, stopped := p.run, p.state, p.stopped
		p.mu.Unlock()
		switch {
		case stopped:
			return "", ErrStopped
		case state == StateFailed:
			return "", fmt.Errorf("Process %q has failed: it crashed %d times within %g minutes; see its output with `barn logs %s`",
				p.spec.Name, MaxCrashes, CrashWindow.Minutes(), p.spec.Name)
		case r == nil:
			return "", fmt.Errorf("Process %q is %s", p.spec.Name, state)
		}
		select {
		case <-r.procDone:
			<-r.exited
			return "", fmt.Errorf("Process %q exited before accepting connections on port %d: %v",
				p.spec.Name, r.port, r.exitErr)
		default:
		}

		r.probeMu.Lock()
		wasReady := r.ready
		r.probeMu.Unlock()
		if wasReady {
			// Quick verification without /proc scan: if the process is still
			// listening and hasn't been stopped or replaced, return at once; if
			// it closed its port to reload, reset readiness and wait again.
			dctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			var d net.Dialer
			conn, err := d.DialContext(dctx, "tcp", r.addr)
			cancel()
			if err == nil {
				conn.Close()
				p.mu.Lock()
				stillStopped := p.stopped
				stillCurrent := p.run == r && p.state == StateRunning
				p.mu.Unlock()
				if stillStopped {
					return "", ErrStopped
				}
				if !stillCurrent {
					continue
				}
				select {
				case <-r.procDone:
					<-r.exited
					return "", fmt.Errorf("Process %q exited before accepting connections on port %d: %v",
						p.spec.Name, r.port, r.exitErr)
				default:
					return r.addr, nil
				}
			}
			p.InvalidateReady(r.addr)
		}

		readyCh := p.beginProbe(r)
		select {
		case <-readyCh:
			p.endProbe(r)
			p.mu.Lock()
			stillStopped := p.stopped
			stillCurrent := p.run == r && p.state == StateRunning
			p.mu.Unlock()
			if stillStopped {
				return "", ErrStopped
			}
			if !stillCurrent {
				continue
			}
			select {
			case <-r.procDone:
				<-r.exited
				return "", fmt.Errorf("Process %q exited before accepting connections on port %d: %v",
					p.spec.Name, r.port, r.exitErr)
			default:
				return r.addr, nil
			}
		case <-p.stopCh:
			p.endProbe(r)
			return "", ErrStopped
		case <-r.procDone:
			p.endProbe(r)
			<-r.exited
			return "", fmt.Errorf("Process %q exited before accepting connections on port %d: %v",
				p.spec.Name, r.port, r.exitErr)
		case <-ctx.Done():
			p.endProbe(r)
			return "", fmt.Errorf("Process %q did not accept connections on port %d: %w",
				p.spec.Name, r.port, context.Cause(ctx))
		}
	}
}

// beginProbe ensures a single readiness prober goroutine is active for r
// while at least one WaitAddr caller is waiting, returning the readiness
// channel to wait on.
func (p *Process) beginProbe(r *run) <-chan struct{} {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	r.waiters++
	ch := r.readyCh
	if r.ready {
		return ch
	}
	if r.probeCancel != nil {
		return ch
	}
	probeCtx, cancel := context.WithCancel(context.Background())
	r.probeGen++
	gen := r.probeGen
	r.probeCancel = cancel
	go p.probeReady(probeCtx, r, gen, ch)
	return ch
}

// endProbe decrements the waiter count for r and cancels its prober if no
// caller is waiting any more.
func (p *Process) endProbe(r *run) {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	r.waiters--
	if r.waiters == 0 && r.probeCancel != nil {
		r.probeCancel()
		r.probeCancel = nil
	}
}

// probeReady polls until r's session listens on r.port and accepts a
// TCP connection, closing ch and marking r ready once it does.
func (p *Process) probeReady(ctx context.Context, r *run, gen uint64, ch chan struct{}) {
	defer func() {
		r.probeMu.Lock()
		if r.probeGen == gen && r.probeCancel != nil {
			r.probeCancel()
			r.probeCancel = nil
		}
		r.probeMu.Unlock()
	}()
	var dialer net.Dialer
	delay := 5 * time.Millisecond
	const maxDelay = 25 * time.Millisecond
	for {
		// The command leads its own session (Setsid).
		ok, err := listening(r.port, r.cmd.Process.Pid)
		if err != nil {
			// Without the socket table, the connection alone decides.
			p.log.Warn("reading listening sockets", "err", err)
			ok = true
		}
		if ok {
			dctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			conn, err := dialer.DialContext(dctx, "tcp", r.addr)
			cancel()
			if err == nil {
				conn.Close()
				r.probeMu.Lock()
				if r.probeGen == gen && r.readyCh == ch {
					r.ready = true
					select {
					case <-ch:
					default:
						close(ch)
					}
					// Retire this prober atomically with publishing readiness so
					// a concurrent InvalidateReady cannot observe a stale
					// non-nil probeCancel and skip launching a fresh prober.
					if r.probeCancel != nil {
						cancel := r.probeCancel
						r.probeCancel = nil
						cancel()
					}
				}
				r.probeMu.Unlock()
				return
			}
		}
		select {
		case <-r.procDone:
			return
		case <-ctx.Done():
			return
		case <-time.After(delay):
			if delay < maxDelay {
				delay = min(delay*2, maxDelay)
			}
		}
	}
}

// stop stops the Process for good: it cancels a pending restart, and sends
// SIGTERM to everything in a running command's session, then SIGKILL to what
// hasn't exited after StopTimeout or when ctx is done.
func (p *Process) stop(ctx context.Context) {
	p.mu.Lock()
	// Stopping a Process that was running, or about to restart, is an
	// event; stopping one that failed or was already stopped isn't.
	if !p.stopped {
		if p.state == StateRunning || p.state == StateRestarting {
			defer p.emitStopped()
		}
		p.stopped = true
		close(p.stopCh)
	}
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	r := p.run
	if r == nil {
		p.state = StateStopped
	}
	p.mu.Unlock()
	if r == nil {
		return
	}
	if err := signalSession(r.cmd.Process.Pid, syscall.SIGTERM); err != nil {
		p.log.Warn("signalling process", "err", err)
	}
	ctx, cancel := context.WithTimeout(ctx, StopTimeout)
	defer cancel()
	select {
	case <-r.exited:
		// The shell may exit before what it started has.
		waitSessionEmpty(ctx, r.cmd.Process.Pid)
	case <-ctx.Done():
	}
	p.killSession(r)
	<-r.exited
}

// killSession kills whatever is still running in r's session.
func (p *Process) killSession(r *run) {
	if err := killSession(r.cmd.Process.Pid); err != nil {
		p.log.Warn("killing what the process left running", "err", err)
	}
}
