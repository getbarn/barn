// Package service is the Service Manager (ADR-0001, ADR-0005): Services are
// shared containers, one per Engine and version (redis:7), started on the
// first connection to the port Barn listens on for them and stopped once
// they have had no connections and no running Worktree depending on them
// for the Service idle timeout.
//
// What a Service of an Engine runs, and when it is ready, is the Engine's
// manifest (package engine): the Manager turns it into a container and runs
// its readiness probes.
package service

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/getbarn/barn/internal/activity"
	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/container"
	"github.com/getbarn/barn/internal/engine"
)

// Ref names a Service: an engine (by name) at a version, such as redis at
// "7". Config, the Registry and the API all name Services this way.
type Ref struct {
	Engine  string `json:"engine"`
	Version string `json:"version"`
}

// Name is how the CLI and API name the Service, such as "redis:7".
func (r Ref) Name() string { return r.Engine + ":" + r.Version }

// Service is an Engine at a version, listening on Port.
type Service struct {
	Engine  *engine.Manifest
	Version string
	Port    int
}

// Ref names s.
func (s Service) Ref() Ref { return Ref{Engine: s.Engine.Name, Version: s.Version} }

// Name is how the CLI and API name the Service, such as "redis:7".
func (s Service) Name() string { return s.Ref().Name() }

// States a Service can be in.
const (
	// Stopped: its container isn't running (or Barn doesn't know it is).
	Stopped = "stopped"
	// Starting: a connection or `services up` is starting it.
	Starting = "starting"
	// Running: it is ready for clients.
	Running = "running"
	// Idle: it was stopped after its idle timeout; the next connection
	// starts it again.
	Idle = "idle"
)

// DefaultIdleTimeout is how long a Service may go without connections and
// without a running Worktree using it before it is stopped, unless
// service_idle_timeout is configured.
const DefaultIdleTimeout = 15 * time.Minute

// DefaultStartTimeout is how long a Service gets to be ready after its
// container is started. It doesn't cover pulling the image, which normally
// happens in the background before the first connection.
const DefaultStartTimeout = 60 * time.Second

// Options configure a Manager.
type Options struct {
	// Engine runs the containers.
	Engine container.Engine
	// Clock decides when a Service is Idle.
	Clock clock.Clock
	Log   *slog.Logger
	// Hosts are the addresses each Service listens on, normally
	// 127.0.0.1 and ::1. Listening on the first one must succeed; the
	// others are best effort (a machine without IPv6). The first is the
	// host clients are given.
	Hosts []string
	// Prefix starts the name of every container and volume, normally
	// "barn": redis:7 runs as barn-redis-7.
	Prefix string
	// IdleTimeout is read every time a Service starts; nil or 0 means
	// DefaultIdleTimeout.
	IdleTimeout func() time.Duration
	// Proxy reports whether Barn should proxy TCP connections to
	// HostNetwork Services (default true when nil). When false, HostNetwork
	// Services bind directly on their Service port while running (zero proxy
	// hops) and Barn re-binds its wake-up listener whenever they stop.
	Proxy func() bool
	// StartTimeout is DefaultStartTimeout if 0.
	StartTimeout time.Duration
	// PortHolders describes who holds a port Barn can't listen on, for
	// the Service's error, such as "nginx (pid 4242)"; "" (or nil) if it
	// can't tell.
	PortHolders func(port int) string
	// OnStarted and OnStopped, if set, are told every time a Service's
	// container is started and ready, or stopped after running (by hand,
	// Idle or Close). They are called while the Service can't start or
	// stop, so they must return quickly and must not call the Manager.
	OnStarted, OnStopped func(Status)
}

// Status is what a Service is doing.
type Status struct {
	Service
	// Host is where clients connect, with Service.Port.
	Host  string
	State string
	// Error is why the Service can't be used: Barn can't listen on its
	// port, or its last start failed. "" if it is fine.
	Error string
}

// Manager runs Services. It is safe for concurrent use.
type Manager struct {
	opts    Options
	log     *slog.Logger
	ctx     context.Context // cancelled by Close
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	startWG sync.WaitGroup // tracks manager-owned startOp goroutines drained by Close

	mu           sync.RWMutex
	services     map[string]*managed   // by Name
	pendingStops map[*managed]struct{} // unserved Services whose Stop failed, drained on Close
	closed       bool
}

// New returns a Manager serving no Services yet.
func New(opts Options) *Manager {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	opts.Prefix = cmp.Or(opts.Prefix, "barn")
	opts.StartTimeout = cmp.Or(opts.StartTimeout, DefaultStartTimeout)
	m := &Manager{
		opts:         opts,
		log:          opts.Log,
		services:     map[string]*managed{},
		pendingStops: map[*managed]struct{}{},
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m
}

// startOp tracks an in-flight container Start running under Manager's context
// so caller cancellation only stops waiting, subsequent Up calls join it, and
// Down/Close cancel and drain it cleanly without orphaning late-starting
// containers.
type startOp struct {
	done         chan struct{}
	spec         container.Spec
	reservations []*portReservation
	direct       bool
	cancel       context.CancelFunc

	// Written before closing done:
	id       string
	addr     string
	err      error
	finished time.Time
}

// managed is one Service the Manager serves.
type managed struct {
	// Service and spec change when Update gives the Service a new
	// manifest: they are written holding both lifecycle and mu, so read
	// them holding either (see current).
	Service
	spec container.Spec
	// name and container are the Service's and its container's names,
	// which never change.
	name, container string

	m         *Manager
	primaryLn net.Listener
	extraLns  []net.Listener
	// activity sees every connection, and every running Worktree using
	// the Service (as one long connection), and decides when it is Idle.
	activity *activity.Tracker

	// lifecycle serialises starting and stopping the container and supports
	// context-cancellable waits (capacity-1 semaphore).
	lifecycle     chan struct{}
	reservedPorts []*portReservation
	watchCancel   context.CancelFunc
	watchGen      uint64

	mu              sync.Mutex
	state           string
	containerActive bool              // true while container is running or initializing (even if waitReady timed out/cancelled)
	ambiguousStart  bool              // true after an accepted Start was interrupted/timed out so cleanup never skips stopping
	unsettledUntil  time.Time         // until when a start the engine never confirmed may still take effect, see startSettleTimeout
	specStale       bool              // true when an adopted container failed SpecMatches and awaits recreation
	startOp         *startOp          // non-nil while an Engine.Start call is in flight or awaiting collection
	containerID     string            // verified container ID when reported by container.VerifiedEngine
	addr            string            // the container's published address while Running
	ports           map[int]string    // container port → published host address while Running
	portVerified    map[int]time.Time // container port → wall-clock time last confirmed running
	direct          bool              // true while container itself holds Service.Port (--network=host direct mode)
	err             string
	conns           map[net.Conn]bool
	// unserved is set once Unserve stops serving it: nothing may start
	// its container again.
	unserved bool
}

func (s *managed) lockLifecycle() {
	s.lifecycle <- struct{}{}
}

func (s *managed) lockLifecycleCtx(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case s.lifecycle <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *managed) unlockLifecycle() {
	<-s.lifecycle
}

// prepareInspectTimeout bounds background container adoption inspection so a
// stalled container engine cannot hold s.lifecycle indefinitely.
const prepareInspectTimeout = 5 * time.Second

// startSettleTimeout is how long after the engine failed to confirm a start
// (container.ErrStartUnconfirmed) the container may still appear. Until then,
// stopping the Service watches for it rather than trusting that a container
// that isn't running stays that way.
const startSettleTimeout = 5 * time.Second

// startSettleInterval is how often the engine is asked meanwhile.
const startSettleInterval = 50 * time.Millisecond

// forwardVerifyTTL is how long a running Service's cached published port
// addresses are reused without re-inspecting the container via the engine API.
const forwardVerifyTTL = 2 * time.Second

// directWatchInterval is how often a direct-mode Service checks whether its
// container was killed externally so Barn can restore its wake-up listener.
const directWatchInterval = 2 * time.Second

var errContainerExited = errors.New("container exited before becoming ready")

// Serve starts listening for the Service on its port, if it isn't served
// yet. Its container starts on the first connection. In the background it
// makes sure the image is pulled, so the first connection doesn't wait for
// a download, and adopts a container left running by an earlier daemon.
//
// A Service whose port can't be bound is still served (and listed, with the
// error) but can't be connected to.
func (m *Manager) Serve(svc Service) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.services[svc.Name()] != nil {
		return
	}
	spec := m.spec(svc)
	s := &managed{
		Service:   svc,
		m:         m,
		spec:      spec,
		name:      svc.Name(),
		container: spec.Name,
		lifecycle: make(chan struct{}, 1),
		state:     Stopped,
		conns:     map[net.Conn]bool{},
	}
	s.activity = activity.New(m.opts.Clock, m.idleTimeout(), s.goIdle)
	m.services[svc.Name()] = s
	s.startListeners(false, true)
	m.wg.Go(s.prepare)
}

// startListeners binds any missing listeners for s (the primary loopback
// address and any companion addresses such as ::1). When preserveErr is true,
// s.err is left unchanged (e.g. when restoring listeners after a failed start).
// holdsManagerMu must be true only when the caller already holds m.mu.
func (s *managed) startListeners(preserveErr, holdsManagerMu bool) bool {
	s.mu.Lock()
	if s.unserved || s.m.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	needPrimary := s.primaryLn == nil && len(s.m.opts.Hosts) > 0
	needExtras := len(s.extraLns) == 0 && len(s.m.opts.Hosts) > 1
	port := s.Service.Port
	s.mu.Unlock()
	if !needPrimary && !needExtras {
		return true
	}

	var primary net.Listener
	var extras []net.Listener
	var errMsg string
	if needPrimary {
		ln, err := listen(net.JoinHostPort(s.m.opts.Hosts[0], strconv.Itoa(port)))
		if err != nil {
			errMsg = fmt.Sprintf("Barn can't listen on port %d: %v", port, err)
			if s.m.opts.PortHolders != nil {
				if holders := s.m.opts.PortHolders(port); holders != "" {
					errMsg += "; it is in use by " + holders
				}
			}
			s.m.log.Error("serving Service", "service", s.Name(), "err", err)
		} else {
			primary = ln
		}
	}
	if needExtras {
		// Bind companion listeners (such as ::1) independently of whether
		// primary (127.0.0.1) succeeded, so an adopted direct-mode container
		// already occupying IPv4 still gets IPv6 forwarding.
		for _, host := range s.m.opts.Hosts[1:] {
			ln, err := listen(net.JoinHostPort(host, strconv.Itoa(port)))
			if err != nil {
				s.m.log.Warn("serving Service", "service", s.Name(), "err", err)
				continue
			}
			extras = append(extras, ln)
		}
	}

	var toAccept []net.Listener
	s.mu.Lock()
	if s.unserved || s.m.ctx.Err() != nil {
		s.mu.Unlock()
		if primary != nil {
			primary.Close()
		}
		for _, ln := range extras {
			ln.Close()
		}
		return false
	}
	if primary != nil {
		if s.primaryLn == nil {
			s.primaryLn = primary
			toAccept = append(toAccept, primary)
		} else {
			primary.Close()
		}
	}
	if len(extras) > 0 {
		if len(s.extraLns) == 0 {
			s.extraLns = extras
			toAccept = append(toAccept, extras...)
		} else {
			for _, ln := range extras {
				ln.Close()
			}
		}
	}
	bound := s.primaryLn != nil || len(s.m.opts.Hosts) == 0
	if !preserveErr {
		if bound {
			s.err = ""
		} else if errMsg != "" {
			s.err = errMsg
		}
	}
	s.mu.Unlock()

	if len(toAccept) > 0 {
		if !holdsManagerMu {
			s.m.mu.RLock()
		}
		closed := s.m.closed
		if !closed {
			for _, ln := range toAccept {
				s.m.wg.Go(func() { s.accept(ln) })
			}
		}
		if !holdsManagerMu {
			s.m.mu.RUnlock()
		}
		if closed {
			for _, ln := range toAccept {
				ln.Close()
			}
			return false
		}
	}
	return bound
}

// startCompanionListeners binds any missing companion listeners (such as ::1)
// without touching the primary IPv4 listener (used when adopting or running a
// direct-mode container that already owns the primary IPv4 port).
func (s *managed) startCompanionListeners() {
	s.mu.Lock()
	if s.unserved || s.m.ctx.Err() != nil || len(s.extraLns) > 0 || len(s.m.opts.Hosts) <= 1 {
		s.mu.Unlock()
		return
	}
	port := s.Service.Port
	s.mu.Unlock()

	var extras []net.Listener
	for _, host := range s.m.opts.Hosts[1:] {
		ln, err := listen(net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			s.m.log.Warn("serving Service", "service", s.Name(), "err", err)
			continue
		}
		extras = append(extras, ln)
	}
	if len(extras) == 0 {
		return
	}
	s.mu.Lock()
	if s.unserved || s.m.ctx.Err() != nil || len(s.extraLns) > 0 {
		s.mu.Unlock()
		for _, ln := range extras {
			ln.Close()
		}
		return
	}
	s.extraLns = extras
	s.mu.Unlock()

	s.m.mu.RLock()
	closed := s.m.closed
	if !closed {
		for _, ln := range extras {
			s.m.wg.Go(func() { s.accept(ln) })
		}
	}
	s.m.mu.RUnlock()
	if closed {
		for _, ln := range extras {
			ln.Close()
		}
	}
}

// closePrimaryListener releases only the primary loopback listener (e.g.
// 127.0.0.1:port) so a direct-mode container can bind it, while keeping
// companion listeners (such as ::1:port) alive to forward IPv6 clients.
func (s *managed) closePrimaryListener() {
	s.mu.Lock()
	ln := s.primaryLn
	s.primaryLn = nil
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
}

func (s *managed) closeListeners() {
	s.mu.Lock()
	primary := s.primaryLn
	extras := s.extraLns
	s.primaryLn = nil
	s.extraLns = nil
	s.mu.Unlock()
	if primary != nil {
		primary.Close()
	}
	for _, ln := range extras {
		ln.Close()
	}
}

// listenRetry is how long listen waits for an address in use to be freed.
const listenRetry = time.Second

// listen listens on the TCP address addr, waiting up to listenRetry for it
// if it is in use. A port is often in use for a moment after its listener
// closes: a program starting holds a copy of every socket of the process
// that starts it until it runs, so the listener of a Service the daemon
// served before it restarted can outlive its Close by a few milliseconds.
// A port another program listens on is still in use after the wait.
func listen(addr string) (net.Listener, error) {
	deadline := time.Now().Add(listenRetry)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil || !errors.Is(err, syscall.EADDRINUSE) || time.Now().After(deadline) {
			return ln, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serviceHost is the primary loopback IP Services bind to.
func (m *Manager) serviceHost() string {
	if len(m.opts.Hosts) > 0 && m.opts.Hosts[0] != "" {
		return m.opts.Hosts[0]
	}
	return "127.0.0.1"
}

// hostNetwork reports whether svc should run in --network=host mode on the
// active container engine. On engines where --network=host does not share the
// host loopback namespace (Docker Desktop, older Rootless Docker, non-Linux),
// Barn falls back to bridge port publishing automatically. An error means the
// engine could not be queried and callers must not assume bridge fallback.
func (m *Manager) hostNetwork(ctx context.Context, svc Service) (bool, error) {
	if !svc.Engine.HostNetwork {
		return false, nil
	}
	if hns, ok := m.opts.Engine.(container.HostNetworkSupport); ok {
		return hns.SupportsHostNetwork(ctx)
	}
	return true, nil
}

// useProxy reports whether Barn should proxy TCP traffic to svc instead of
// letting the container bind svc.Port directly in host-network mode.
func (m *Manager) useProxy(svc Service) bool {
	if !svc.Engine.HostNetwork {
		return true
	}
	return m.opts.Proxy == nil || m.opts.Proxy()
}

// IsDirect reports whether the served Service called name effectively runs in
// direct (service_proxy = false + supported --network=host) mode.
func (m *Manager) IsDirect(ctx context.Context, name string) bool {
	s, ok := m.lookup(name)
	if !ok {
		return false
	}
	svc, _ := s.current()
	useHostNet, err := m.hostNetwork(ctx, svc)
	if err != nil || !useHostNet {
		return false
	}
	return !m.useProxy(svc)
}

// effectiveContainerAddr resolves the {host}, {port}, and {web_port} values
// used inside the container across environment variables, startup commands,
// and command readiness probes.
func (m *Manager) effectiveContainerAddr(svc Service, spec container.Spec) (host string, port, webPort int) {
	e := svc.Engine
	if spec.NetworkMode == "host" {
		host = spec.Host
		if host == "" {
			host = m.serviceHost()
		}
		port = spec.HostPort
		if port == 0 {
			port = svc.Port
		}
		webPort = spec.HostWebPort
		if e.WebPort != 0 && webPort == 0 {
			webPort = e.WebPort
		}
		return host, port, webPort
	}
	if e.HostNetwork {
		// Bridge-mode fallback for a HostNetwork Engine: bind all interfaces
		// inside the container on the Engine's standard ports.
		return "0.0.0.0", e.Port, e.WebPort
	}
	return "127.0.0.1", e.Port, e.WebPort
}

// spec is the container that runs svc. Its Image is "" if svc's Engine
// has no image for its version (see engine.Manifest.ImageRef).
func (m *Manager) spec(svc Service) container.Spec {
	return m.specFor(svc, svc.Engine.HostNetwork, "", 0, 0)
}

func (m *Manager) specFor(svc Service, useHostNet bool, host string, hostPort, hostWebPort int) container.Spec {
	e := svc.Engine
	name := m.Volume(svc.Ref()) // the container is named like its volume
	image, _ := e.ImageRef(svc.Version)
	spec := container.Spec{
		Name:         name,
		Image:        image,
		Labels:       map[string]string{"dev.getbarn.service": svc.Name()},
		Port:         e.Port,
		Volume:       name,
		VolumeTarget: e.DataDir,
	}
	if e.WebPort != 0 {
		spec.ExtraPorts = []int{e.WebPort}
	}
	if e.HostNetwork && useHostNet {
		if host == "" {
			host = m.serviceHost()
		}
		if hostPort == 0 {
			hostPort = svc.Port
		}
		if e.WebPort != 0 && hostWebPort == 0 {
			hostWebPort = e.WebPort
		}
		spec.NetworkMode = "host"
		spec.Host = host
		spec.HostPort = hostPort
		spec.HostWebPort = hostWebPort
	}
	if e.HostNetwork {
		ehost, eport, eweb := m.effectiveContainerAddr(svc, spec)
		spec.Env = e.ContainerEnvFor(svc.Version, ehost, eport, eweb)
		spec.Cmd = e.ContainerCmdFor(svc.Version, ehost, eport, eweb)
	} else {
		spec.Env = e.ContainerEnv(svc.Version)
		spec.Cmd = e.ContainerCmd(svc.Version)
	}
	return spec
}

func (m *Manager) idleTimeout() time.Duration {
	if m.opts.IdleTimeout == nil {
		return DefaultIdleTimeout
	}
	return cmp.Or(m.opts.IdleTimeout(), DefaultIdleTimeout)
}

func (m *Manager) lookup(name string) (*managed, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.services[name]
	return s, ok
}

// LookupByEngine returns the name of the served Service for engineName:
// defaultVersion if it is served, otherwise the lexicographically first
// served version of engineName.
func (m *Manager) LookupByEngine(engineName, defaultVersion string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var best string
	for name := range m.services {
		eng, ver, ok := strings.Cut(name, ":")
		if !ok || eng != engineName {
			continue
		}
		if ver == defaultVersion {
			return name, true
		}
		if best == "" || name < best {
			best = name
		}
	}
	return best, best != ""
}

// Use records that a running Worktree uses the Service called name: it
// isn't Idle until release is called (when the Worktree stops or is Idle).
// It doesn't start the Service; connections do.
func (m *Manager) Use(name string) (release func()) {
	s, ok := m.lookup(name)
	if !ok {
		return func() {}
	}
	return s.activity.Begin()
}

// Up starts the Service called name and waits until it is ready. It goes
// Idle like a Service started by a connection.
func (m *Manager) Up(ctx context.Context, name string) error {
	s, ok := m.lookup(name)
	if !ok {
		return fmt.Errorf("no Service %s", name)
	}
	_, err := s.ensure(ctx, true)
	return err
}

// Pull makes sure the image of the Service called name is available,
// downloading it if it isn't, within ctx rather than Up's start timeout:
// call it before Up when a first download mustn't count against that.
func (m *Manager) Pull(ctx context.Context, name string) error {
	s, ok := m.lookup(name)
	if !ok {
		return fmt.Errorf("no Service %s", name)
	}
	_, spec := s.current()
	return m.opts.Engine.Pull(ctx, spec.Image)
}

// Exec runs cmd inside the container of the Service called name, starting
// it first if needed (like Up), and returns what it printed and how it
// exited. Callers keep the Service from going Idle meanwhile with Use.
func (m *Manager) Exec(ctx context.Context, name string, cmd []string) (container.Output, error) {
	s, ok := m.lookup(name)
	if !ok {
		return container.Output{}, fmt.Errorf("no Service %s", name)
	}
	if running, containerID, err := s.fastRunning(); err != nil {
		return container.Output{}, err
	} else if running {
		out, err := s.execContainer(ctx, s.container, containerID, cmd)
		// Retry only when the engine positively reports the container was not
		// running (or its verified Barn container ID rotated), so cmd never
		// started; never re-execute on post-start, ownership, or ambiguous
		// errors that could duplicate destructive DB/bucket commands.
		if err == nil || !errors.Is(err, container.ErrNotRunning) || ctx.Err() != nil {
			return out, err
		}
		if _, err := s.ensure(ctx, true); err != nil {
			return container.Output{}, err
		}
		return s.execContainer(ctx, s.container, s.currentContainerID(), cmd)
	}
	if _, err := s.ensure(ctx, false); err != nil {
		return container.Output{}, err
	}
	return s.execContainer(ctx, s.container, s.currentContainerID(), cmd)
}

// Forward starts the Service called name if needed, like Up, and returns
// the host address its container port port (the Engine's Port or WebPort,
// as a Service Domain's is) is published on, for the proxy to forward to.
func (m *Manager) Forward(ctx context.Context, name string, port int) (string, error) {
	s, ok := m.lookup(name)
	if !ok {
		return "", fmt.Errorf("no Service %s", name)
	}
	if published, ok, err := s.fastPort(port); err != nil {
		return "", err
	} else if ok {
		return published, nil
	}
	if err := s.lockLifecycleCtx(ctx); err != nil {
		return "", err
	}
	defer s.unlockLifecycle()
	for attempt := 0; ; attempt++ {
		if published, ok, err := s.fastPort(port); err != nil {
			return "", err
		} else if ok {
			return published, nil
		}
		svc, _ := s.current()
		if port == 0 || (port != svc.Engine.Port && port != svc.Engine.WebPort) {
			return "", fmt.Errorf("Service %s doesn't publish port %d", name, port)
		}
		addr, err := s.ensureLocked(ctx, false)
		if err != nil {
			return "", err
		}
		if published, ok, err := s.fastPort(port); err != nil {
			return "", err
		} else if ok {
			return published, nil
		}
		_, published, running, err := s.inspectContainer(ctx, s.container, port)
		switch {
		case err != nil:
			return "", fmt.Errorf("finding Service %s's port %d: %w", name, port, err)
		case running && published != "":
			s.mu.Lock()
			if s.ports == nil {
				s.ports = map[int]string{}
			}
			if s.portVerified == nil {
				s.portVerified = map[int]time.Time{}
			}
			s.ports[port] = published
			s.portVerified[port] = time.Now()
			s.mu.Unlock()
			return published, nil
		case attempt > 0:
			return "", fmt.Errorf("Service %s isn't running", name)
		}
		// Stopped between ensure and now: start it again.
		s.forget(addr)
	}
}

// Down stops the Service called name and closes its connections. The next
// connection starts it again.
func (m *Manager) Down(ctx context.Context, name string) error {
	s, ok := m.lookup(name)
	if !ok {
		return fmt.Errorf("no Service %s", name)
	}
	return s.stop(ctx, Stopped)
}

// Status is the Service called name's Status.
func (m *Manager) Status(name string) (Status, bool) {
	s, ok := m.lookup(name)
	if !ok {
		return Status{}, false
	}
	return s.status(), true
}

// List is every Service's Status, sorted by name.
func (m *Manager) List() []Status {
	m.mu.RLock()
	all := make([]*managed, 0, len(m.services))
	for _, s := range m.services {
		all = append(all, s)
	}
	m.mu.RUnlock()
	out := make([]Status, 0, len(all))
	for _, s := range all {
		out = append(out, s.status())
	}
	slices.SortFunc(out, func(a, b Status) int { return strings.Compare(a.Name(), b.Name()) })
	return out
}

// Close stops listening, closes every connection and stops every Service
// that is running, initializing, or pending stop after an earlier failed Unserve.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	all := make([]*managed, 0, len(m.services)+len(m.pendingStops))
	for _, s := range m.services {
		all = append(all, s)
	}
	for s := range m.pendingStops {
		all = append(all, s)
	}
	m.mu.Unlock()
	m.cancel()
	for _, s := range all {
		s.activity.Reset()
		s.closeListeners()
		s.closeConns()
	}
	m.wg.Wait()
	var wg sync.WaitGroup
	for _, s := range all {
		if s.isActive() {
			wg.Go(func() { s.stop(ctx, Stopped) })
		}
	}
	wg.Wait()
	m.startWG.Wait()
}

func (s *managed) isActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == Running || s.containerActive || s.ambiguousStart || s.startOp != nil
}

// startAmbiguous reports whether a container may be running, or start later,
// though starting it failed with err.
func startAmbiguous(err error) bool {
	return errors.Is(err, container.ErrStartUnconfirmed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// collectStartLocked records what became of op, which is done. The caller
// holds s.lifecycle.
func (s *managed) collectStartLocked(op *startOp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.startOp == op {
		s.startOp = nil
	}
	if op.id != "" {
		s.containerID = op.id
	}
	switch {
	case op.err == nil:
		s.ambiguousStart, s.unsettledUntil = false, time.Time{}
	case startAmbiguous(op.err):
		s.ambiguousStart = true
		if errors.Is(op.err, container.ErrStartUnconfirmed) {
			s.unsettledUntil = op.finished.Add(startSettleTimeout)
		}
	}
}

func (s *managed) currentContainerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.containerID
}

func (s *managed) inspectContainer(ctx context.Context, name string, port int) (id, addr string, running bool, err error) {
	if ve, ok := s.m.opts.Engine.(container.VerifiedEngine); ok {
		return ve.InspectService(ctx, name, s.Name(), port)
	}
	addr, running, err = s.m.opts.Engine.Running(ctx, name, port)
	return "", addr, running, err
}

func (s *managed) startContainer(ctx context.Context, spec container.Spec) (id, addr string, err error) {
	if ve, ok := s.m.opts.Engine.(container.VerifiedEngine); ok {
		return ve.StartVerified(ctx, spec)
	}
	addr, err = s.m.opts.Engine.Start(ctx, spec)
	return "", addr, err
}

func (s *managed) execContainer(ctx context.Context, name, expectedID string, cmd []string) (container.Output, error) {
	if ve, ok := s.m.opts.Engine.(container.VerifiedEngine); ok {
		return ve.ExecVerified(ctx, name, expectedID, s.Name(), cmd)
	}
	return s.m.opts.Engine.Exec(ctx, name, cmd)
}

func (s *managed) stopContainer(ctx context.Context, name, expectedID string) error {
	if ve, ok := s.m.opts.Engine.(container.VerifiedEngine); ok {
		return ve.StopVerified(ctx, name, expectedID, s.Name())
	}
	return s.m.opts.Engine.Stop(ctx, name)
}

func (s *managed) status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	host := ""
	if len(s.m.opts.Hosts) > 0 {
		host = s.m.opts.Hosts[0]
	}
	return Status{Service: s.Service, Host: host, State: s.state, Error: s.err}
}

// prepare adopts the container if it is already running, matches the current
// spec, and passes readiness probes, so it goes Idle; otherwise it tracks a
// still-initializing container's port reservations or pulls its image outside
// s.lifecycle.
func (s *managed) prepare() {
	ctx := s.m.ctx
	var pullImage string

	if err := s.lockLifecycleCtx(ctx); err != nil {
		return
	}
	s.mu.Lock()
	if s.unserved || s.state != Stopped || s.containerActive || s.ambiguousStart || s.startOp != nil {
		s.mu.Unlock()
		s.unlockLifecycle()
		return
	}
	svc, spec := s.Service, s.spec
	s.mu.Unlock()

	inspectCtx, inspectCancel := context.WithTimeout(ctx, prepareInspectTimeout)
	id, addr, running, err := s.inspectContainer(inspectCtx, s.container, spec.Port)
	if err != nil {
		inspectCancel()
		s.unlockLifecycle()
		s.m.log.Warn("checking Service", "service", s.Name(), "err", err)
		return
	}
	if running {
		now := time.Now()
		ports := map[int]string{}
		verified := map[int]time.Time{}
		if addr != "" {
			ports[spec.Port] = addr
			verified[spec.Port] = now
		}
		directAddr := net.JoinHostPort(s.m.serviceHost(), strconv.Itoa(svc.Port))
		adoptedDirect := addr != "" && addr == directAddr
		adoptedSpec := spec
		var reservations []*portReservation
		if svc.Engine.HostNetwork {
			if host, port, ok := parseHostPort(addr); ok && host == s.m.serviceHost() && (adoptedDirect || (port >= minBackendPort && port <= maxBackendPort)) {
				var webPort int
				if svc.Engine.WebPort != 0 {
					if _, waddr, wrunning, werr := s.inspectContainer(inspectCtx, s.container, svc.Engine.WebPort); werr == nil && wrunning && waddr != "" {
						ports[svc.Engine.WebPort] = waddr
						verified[svc.Engine.WebPort] = now
						if _, wp, ok := parseHostPort(waddr); ok {
							webPort = wp
							if r, ok := reserveSpecificBackendPort(host, wp, true); ok {
								reservations = append(reservations, r)
							}
						}
					}
				}
				if !adoptedDirect {
					if r, ok := reserveSpecificBackendPort(host, port, true); ok {
						reservations = append(reservations, r)
					}
				}
				adoptedSpec = s.m.specFor(svc, true, host, port, webPort)
			} else {
				adoptedSpec = s.m.specFor(svc, false, "", 0, 0)
			}
		}

		// Verify the running container matches our expected spec (not an old
		// un-migrated container from an interrupted update or an unmanaged one).
		specMatches := addr != ""
		if specMatches {
			if sc, ok := s.m.opts.Engine.(container.SpecChecker); ok {
				matches, merr := sc.SpecMatches(inspectCtx, adoptedSpec)
				if merr != nil {
					inspectCancel()
					releaseReservations(reservations)
					s.unlockLifecycle()
					s.m.log.Warn("checking Service container spec", "service", s.Name(), "err", merr)
					return
				}
				specMatches = matches
			}
		}
		inspectCancel()

		// Never mark a still-initializing container Running without verifying
		// readiness first: if it isn't ready yet (or has an outdated spec), keep
		// its port reservations and track it as active so the next Up finishes
		// waiting or cleanly recreates it.
		ready := false
		if specMatches && addr != "" {
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			ready = s.checkReadyOnce(probeCtx, svc, adoptedSpec, addr, ports) == nil
			cancel()
		}

		s.mu.Lock()
		canAdopt := !s.unserved && s.state == Stopped && !s.containerActive && !s.ambiguousStart && s.startOp == nil
		if canAdopt {
			s.containerActive = true
			s.specStale = !specMatches
			if id != "" {
				s.containerID = id
			}
			if specMatches {
				s.spec = adoptedSpec
			}
			if ready {
				s.state, s.addr, s.ports, s.portVerified, s.direct = Running, addr, ports, verified, adoptedDirect
				if adoptedDirect {
					s.err = ""
				}
			} else if adoptedDirect {
				s.direct = true
			}
		}
		s.mu.Unlock()
		if canAdopt {
			s.reservedPorts = reservations
			if adoptedDirect {
				s.closePrimaryListener()
				s.startCompanionListeners()
				s.startDirectWatchLocked()
			}
			s.unlockLifecycle()
			if ready {
				s.activity.Touch()
			}
			return
		}
		releaseReservations(reservations)
		s.unlockLifecycle()
		return
	}
	inspectCancel()
	pullImage = spec.Image
	s.unlockLifecycle()
	s.pull(pullImage)
}

// pull pulls image in the background of the daemon's life, so the
// Service's next start doesn't wait for a download.
func (s *managed) pull(image string) {
	if image == "" {
		return // its Engine has no image for its version: starting it says so
	}
	ctx := s.m.ctx
	if err := s.m.opts.Engine.Pull(ctx, image); err != nil && ctx.Err() == nil {
		s.m.log.Warn("pulling Service image", "service", s.Name(), "image", image, "err", err)
	}
}

// current is the Service and its container's spec, which Update changes.
func (s *managed) current() (Service, container.Spec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Service, s.spec
}

// Name is how the CLI and API name the Service, such as "redis:7".
func (s *managed) Name() string { return s.name }

func (s *managed) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.m.log.Error("accepting Service connection", "service", s.Name(), "err", err)
			}
			return
		}
		s.m.wg.Go(func() { s.handle(conn) })
	}
}

// handle holds a client connection, without reading it, until the Service
// is ready, then forwards it to the container.
func (s *managed) handle(conn net.Conn) {
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	end := s.activity.Begin()
	defer end()
	addr, ok, err := s.trackAndFastAddr(conn)
	if !ok || err != nil {
		return
	}
	defer s.untrack(conn)
	backend, err := s.connectWithHint(s.m.ctx, addr)
	if err != nil {
		if s.m.ctx.Err() == nil {
			s.m.log.Error("starting Service", "service", s.Name(), "err", err)
		}
		return
	}
	defer backend.Close()
	if tc, ok := backend.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	splice(conn, backend)
}

// trackAndFastAddr registers conn for shutdown cleanup and returns the
// cached backend address if s is Running and recently verified, under a
// single lock acquisition.
func (s *managed) trackAndFastAddr(conn net.Conn) (addr string, ok bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m.ctx.Err() != nil || s.unserved {
		return "", false, nil
	}
	s.conns[conn] = true
	if s.state == Running && s.addr != "" && time.Since(s.portVerified[s.spec.Port]) < forwardVerifyTTL {
		return s.addr, true, nil
	}
	return "", true, nil
}

// fastRunning reports whether s is believed Running along with its last
// verified container ID, without taking s.lifecycle or querying the engine.
func (s *managed) fastRunning() (bool, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unserved {
		return false, "", fmt.Errorf("Service %s is no longer served", s.Name())
	}
	return s.state == Running, s.containerID, nil
}

// fastPort returns the cached published address for container port if s is
// Running and that specific port was recently verified, without taking
// s.lifecycle or querying the container engine.
func (s *managed) fastPort(port int) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unserved {
		return "", false, fmt.Errorf("Service %s is no longer served", s.Name())
	}
	if port == 0 || (port != s.Engine.Port && port != s.Engine.WebPort) {
		return "", false, fmt.Errorf("Service %s doesn't publish port %d", s.Name(), port)
	}
	if s.state == Running && time.Since(s.portVerified[port]) < forwardVerifyTTL {
		if published := s.ports[port]; published != "" {
			return published, true, nil
		}
	}
	return "", false, nil
}

// connectWithHint returns a connection to the ready container, dialing
// hintAddr immediately when non-empty and falling back to ensure on failure
// (e.g. if the container was stopped behind Barn's back).
func (s *managed) connectWithHint(ctx context.Context, hintAddr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	for attempt := 0; ; attempt++ {
		addr := hintAddr
		var err error
		if attempt > 0 {
			addr = ""
		}
		if addr == "" {
			addr, err = s.ensure(ctx, attempt > 0)
		}
		if err != nil {
			return nil, err
		}
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil || attempt > 0 {
			return conn, err
		}
		s.forget(addr)
	}
}

// forget marks the Service stopped if it is still running at addr, which
// stopped answering.
func (s *managed) forget(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == Running && s.addr == addr {
		s.state, s.addr, s.ports, s.portVerified = Stopped, "", nil, nil
	}
}

// ensure starts the container unless it is running, waits until it is
// ready and returns its address. With verify, a Service already marked
// Running is confirmed with the container engine first.
func (s *managed) ensure(ctx context.Context, verify bool) (string, error) {
	if err := s.lockLifecycleCtx(ctx); err != nil {
		return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), err)
	}
	defer s.unlockLifecycle()
	return s.ensureLocked(ctx, verify)
}

// launchStartLocked begins an Engine.Start call under an independent bounded
// context (StartTimeout), tracked on m.startWG so caller cancellation never
// cancels or orphans an accepted start and Down/Close can wait for or cancel
// and drain it cleanly. Caller holds s.lifecycle.
func (s *managed) launchStartLocked(spec container.Spec, reservations []*portReservation, direct bool) (*startOp, error) {
	s.m.mu.RLock()
	if s.m.closed {
		s.m.mu.RUnlock()
		return nil, context.Canceled
	}
	startCtx, startCancel := context.WithTimeout(context.Background(), s.m.opts.StartTimeout)
	op := &startOp{
		done:         make(chan struct{}),
		spec:         spec,
		reservations: reservations,
		direct:       direct,
		cancel:       startCancel,
	}
	s.mu.Lock()
	if s.unserved {
		s.mu.Unlock()
		s.m.mu.RUnlock()
		startCancel()
		return nil, fmt.Errorf("Service %s is no longer served", s.Name())
	}
	s.mu.Unlock()
	s.replaceReservationsLocked(s.reservedPorts, reservations)
	s.mu.Lock()
	s.startOp = op
	s.containerActive = true
	s.specStale = false
	s.direct = direct
	s.spec = spec
	s.mu.Unlock()
	s.m.startWG.Add(1)
	s.m.mu.RUnlock()

	go func() {
		defer s.m.startWG.Done()
		id, addr, err := s.startContainer(startCtx, spec)
		startCancel()
		op.id, op.addr, op.err, op.finished = id, addr, err, time.Now()
		close(op.done)
		if s.m.ctx.Err() != nil {
			return
		}
		s.reconcileDetachedStart(op)
	}()
	return op, nil
}

// reconcileDetachedStart finishes tracking an Engine.Start that completed
// after its original caller stopped waiting.
func (s *managed) reconcileDetachedStart(op *startOp) {
	s.lockLifecycle()
	defer s.unlockLifecycle()
	s.mu.Lock()
	if s.startOp != op {
		s.mu.Unlock()
		return
	}
	unserved := s.unserved
	svc := s.Service
	s.mu.Unlock()
	s.collectStartLocked(op)
	if s.m.ctx.Err() != nil {
		return
	}
	if op.err == nil {
		s.mu.Lock()
		s.containerActive = true
		s.direct = op.direct
		s.mu.Unlock()
		if op.direct && !unserved {
			s.startCompanionListeners()
			s.startDirectWatchLocked()
		}
		return
	}
	ambiguous := startAmbiguous(op.err)
	reconcileCtx, reconcileCancel := context.WithTimeout(s.m.ctx, 5*time.Second)
	recID, recAddr, stillRunning, rerr := s.inspectContainer(reconcileCtx, op.spec.Name, op.spec.Port)
	reconcileCancel()
	if stillRunning || rerr != nil || ambiguous {
		activeDirect := op.direct
		if rerr == nil && stillRunning && recAddr != "" {
			activeDirect = recAddr == net.JoinHostPort(s.m.serviceHost(), strconv.Itoa(svc.Port))
		}
		s.mu.Lock()
		s.containerActive = true
		if rerr == nil && stillRunning && recID != "" {
			s.containerID = recID
		}
		s.direct = activeDirect
		s.mu.Unlock()
		if activeDirect && !unserved {
			s.startCompanionListeners()
			s.startDirectWatchLocked()
		}
		return
	}
	s.mu.Lock()
	s.containerActive = false
	s.ambiguousStart = s.unsettledLocked()
	s.containerID = ""
	s.direct = false
	s.mu.Unlock()
	s.releaseReservedPortsLocked()
	if op.direct && !unserved {
		s.startListeners(true, false)
	}
}

// ensureLocked is ensure for a caller holding s.lifecycle.
func (s *managed) ensureLocked(ctx context.Context, verify bool) (string, error) {
	s.mu.Lock()
	running, addr, unserved := s.state == Running, s.addr, s.unserved
	verifiedAt := s.portVerified[s.spec.Port]
	specName, specPort := s.spec.Name, s.spec.Port
	prevID := s.containerID
	wasActive, wasDirect := s.containerActive, s.direct
	inFlight := s.startOp
	svc := s.Service
	prevSpec := s.spec
	s.mu.Unlock()
	if unserved {
		return "", fmt.Errorf("Service %s is no longer served", s.Name())
	}
	if running {
		if !verify && addr != "" && time.Since(verifiedAt) < forwardVerifyTTL {
			return addr, nil
		}
		// Check with the engine rather than trusting an expired address: the
		// container may have been stopped or restarted behind Barn's back, and
		// its old port taken by something else. Refuse expired mappings if
		// reinspection fails or returns an empty published address. When
		// verifying or when the container ID rotated, require full SpecMatches
		// and readiness before adopting the replacement.
		id, now, ok, err := s.inspectContainer(ctx, specName, specPort)
		switch {
		case err != nil:
			return "", fmt.Errorf("verifying Service %s: %w", s.Name(), err)
		case ok && now != "":
			idChanged := prevID != "" && id != "" && id != prevID
			accept := true
			if verify || idChanged {
				if sc, hasSC := s.m.opts.Engine.(container.SpecChecker); hasSC {
					matches, merr := sc.SpecMatches(ctx, prevSpec)
					if merr != nil {
						return "", fmt.Errorf("verifying Service %s spec: %w", s.Name(), merr)
					}
					if !matches {
						accept = false
					}
				}
			}
			if accept && idChanged {
				ports := map[int]string{specPort: now}
				probeCtx, pcancel := context.WithTimeout(ctx, 2*time.Second)
				if rerr := s.checkReadyOnce(probeCtx, svc, prevSpec, now, ports); rerr != nil {
					accept = false
				}
				pcancel()
			}
			if accept {
				ts := time.Now()
				s.mu.Lock()
				if id != "" {
					s.containerID = id
				}
				if s.addr != now {
					// Primary mapping changed (e.g. externally restarted bridge
					// container): drop stale secondary port mappings too.
					s.ports = map[int]string{specPort: now}
					s.portVerified = map[int]time.Time{specPort: ts}
				} else {
					if s.ports == nil {
						s.ports = map[int]string{}
					}
					if s.portVerified == nil {
						s.portVerified = map[int]time.Time{}
					}
					s.ports[specPort] = now
					s.portVerified[specPort] = ts
				}
				s.addr = now
				s.mu.Unlock()
				return now, nil
			}
		}
	}
	// Never stop the watchdog or mutate active/direct ownership if the caller's
	// context already expired while waiting for s.lifecycle.
	if ctx.Err() != nil {
		return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), ctx.Err())
	}

	waitCtx, cancel := context.WithTimeout(ctx, s.m.opts.StartTimeout)
	defer cancel()
	// Stop waiting when the Manager closes, whoever is waiting: Close needs
	// s.lifecycle to stop the container.
	defer context.AfterFunc(s.m.ctx, cancel)()

	// If an earlier Start is still in flight under Manager's context, join it
	// rather than starting a competing Engine.Start or dropping its reservations.
	if inFlight != nil {
		select {
		case <-inFlight.done:
			s.collectStartLocked(inFlight)
			if inFlight.err == nil && inFlight.addr != "" {
				useHostNet, herr := s.m.hostNetwork(waitCtx, svc)
				if herr == nil {
					wantDirect := useHostNet && !s.m.useProxy(svc)
					if inFlight.direct == wantDirect && (inFlight.spec.NetworkMode == "host") == useHostNet {
						ports := map[int]string{inFlight.spec.Port: inFlight.addr}
						if inFlight.spec.NetworkMode == "host" && svc.Engine.WebPort != 0 && inFlight.spec.HostWebPort != 0 {
							ports[svc.Engine.WebPort] = net.JoinHostPort(inFlight.spec.Host, strconv.Itoa(inFlight.spec.HostWebPort))
						}
						if werr := s.waitReady(waitCtx, svc, inFlight.spec, inFlight.addr, ports); werr == nil {
							return s.finishReadyLocked(inFlight.spec, inFlight.id, inFlight.addr, ports, inFlight.reservations, inFlight.direct), nil
						} else {
							return "", s.handleFailedStartLocked(svc, inFlight.spec, inFlight.reservations, inFlight.direct, wasDirect, true, false, werr)
						}
					}
				} else if inFlight.direct {
					s.startCompanionListeners()
					s.startDirectWatchLocked()
				}
			}
			// Re-read current active/direct state after consuming inFlight.
			s.mu.Lock()
			wasActive, wasDirect = s.containerActive, s.direct
			prevSpec = s.spec
			s.mu.Unlock()
		case <-waitCtx.Done():
			return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), waitCtx.Err())
		}
	}

	// Determine host networking BEFORE stopping any watchdog or changing state
	// so a transient /info or /version failure leaves existing ownership intact.
	useHostNet, err := s.m.hostNetwork(waitCtx, svc)
	if err != nil {
		return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), err)
	}
	direct := useHostNet && !s.m.useProxy(svc)

	s.stopDirectWatchLocked()
	s.mu.Lock()
	s.state = Starting
	svc = s.Service
	prevSpec = s.spec
	s.mu.Unlock()

	var avoid []int
	var spec container.Spec
	var reservations []*portReservation
	var ports map[int]string
	var startID string
	var startedThisAttempt bool
	var ambiguousStart bool
	var activeDirect = wasDirect
	var containerRunningAfterFail bool

	for attempt := range 2 {
		startedThisAttempt = false
		ambiguousStart = false
		startID = ""
		addr = ""
		spec, reservations, err = s.prepareStartSpec(waitCtx, svc, prevSpec, useHostNet, direct, avoid)
		if err == nil && direct {
			// Inspect before releasing the primary listener so a transient
			// inspect error never clobbers an existing listener or misreports
			// our own container as a port conflict.
			_, liveAddr, liveRunning, liveErr := s.inspectContainer(waitCtx, s.container, svc.Engine.Port)
			if liveErr != nil {
				err = fmt.Errorf("verifying Service %s: %w", s.Name(), liveErr)
			} else {
				// Release Barn's primary IPv4 wake-up listener on svc.Port so
				// the container can bind svc.Port directly (--network=host)
				// while keeping any IPv6 companion listener forwarding.
				s.closePrimaryListener()
				alreadyOwnsPort := liveRunning && liveAddr != "" && liveAddr == net.JoinHostPort(spec.Host, strconv.Itoa(svc.Port))
				if !alreadyOwnsPort && !portFreeListener(spec.Host, svc.Port) {
					err = fmt.Errorf("direct port %s:%d is already in use", spec.Host, svc.Port)
				}
			}
		}
		if err == nil {
			if spec.Image == "" {
				_, err = svc.Engine.ImageRef(svc.Version)
			} else if waitCtx.Err() != nil {
				err = waitCtx.Err()
			} else {
				var op *startOp
				op, err = s.launchStartLocked(spec, reservations, direct)
				if err == nil {
					startedThisAttempt = true
					select {
					case <-op.done:
						s.collectStartLocked(op)
						startID, addr, err = op.id, op.addr, op.err
						ambiguousStart = startAmbiguous(err)
					case <-waitCtx.Done():
						// Caller gave up while Engine.Start is still running
						// under Manager's context: detach without cancelling op
						// or dropping reservations/active tracking.
						s.mu.Lock()
						s.state, s.addr, s.ports, s.portVerified, s.err = Stopped, "", nil, nil, waitCtx.Err().Error()
						s.containerActive = true
						s.direct = direct
						s.mu.Unlock()
						if direct {
							s.startCompanionListeners()
						}
						return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), waitCtx.Err())
					}
				}
			}
		}
		if err == nil && addr == "" {
			err = fmt.Errorf("container %s returned an empty published address for port %d", spec.Name, spec.Port)
		}
		ports = map[int]string{spec.Port: addr}
		if err == nil && spec.NetworkMode == "host" && svc.Engine.WebPort != 0 && spec.HostWebPort != 0 {
			ports[svc.Engine.WebPort] = net.JoinHostPort(spec.Host, strconv.Itoa(spec.HostWebPort))
		}
		if err == nil {
			err = s.waitReady(waitCtx, svc, spec, addr, ports)
		}
		if err == nil {
			break
		}

		// Reconcile container state using an independent bounded context for
		// EVERY failure path (including preflight/inspect failures) so existing
		// ownership and port reservations are never discarded unless inspection
		// positively confirms the container is not running.
		reconcileCtx, reconcileCancel := context.WithTimeout(s.m.ctx, 5*time.Second)
		recID, recAddr, stillRunning, rerr := s.inspectContainer(reconcileCtx, specName, svc.Engine.Port)
		reconcileCancel()
		if stillRunning || rerr != nil || ambiguousStart {
			containerRunningAfterFail = true
			if rerr == nil && stillRunning && recID != "" {
				s.mu.Lock()
				s.containerID = recID
				s.mu.Unlock()
			}
			switch {
			case rerr == nil && stillRunning && recAddr != "":
				activeDirect = recAddr == net.JoinHostPort(s.m.serviceHost(), strconv.Itoa(svc.Port))
			case startedThisAttempt:
				activeDirect = direct
			default:
				activeDirect = wasDirect
			}
			if !startedThisAttempt {
				// Release any brand-new reservations not already held by s,
				// keeping s.reservedPorts intact for the existing container.
				for _, r := range reservations {
					if r != nil && !slices.Contains(s.reservedPorts, r) {
						r.release()
					}
				}
				reservations = s.reservedPorts
			}
			break
		}

		// Container positively exited or never started: release its ports and
		// retry once on a fresh backend port if a proxied host-network bind
		// conflicted.
		s.replaceReservationsLocked(s.reservedPorts, nil)
		releaseReservations(reservations)
		reservations = nil
		wasActive = false
		wasDirect = false
		bindConflict := errors.Is(err, errContainerExited) || errors.Is(err, container.ErrNotRunning) || errors.Is(err, syscall.EADDRINUSE) ||
			strings.Contains(strings.ToLower(err.Error()), "address already in use")
		if attempt == 0 && !direct && useHostNet && bindConflict && waitCtx.Err() == nil {
			if spec.HostPort != 0 {
				avoid = append(avoid, spec.HostPort)
			}
			if spec.HostWebPort != 0 {
				avoid = append(avoid, spec.HostWebPort)
			}
			prevSpec = container.Spec{}
			continue
		}
		break
	}

	if err != nil {
		_ = wasActive
		s.mu.Lock()
		s.state, s.addr, s.ports, s.portVerified, s.err = Stopped, "", nil, nil, err.Error()
		s.containerActive = containerRunningAfterFail
		if ambiguousStart {
			s.ambiguousStart = true
		} else if !containerRunningAfterFail {
			s.ambiguousStart = s.unsettledLocked() // by an earlier start
		}
		s.direct = activeDirect && containerRunningAfterFail
		if !containerRunningAfterFail {
			s.containerID = ""
		}
		s.mu.Unlock()
		if containerRunningAfterFail {
			s.replaceReservationsLocked(s.reservedPorts, reservations)
			if activeDirect {
				s.startCompanionListeners()
				s.startDirectWatchLocked()
			} else {
				s.startListeners(true, false)
			}
		} else {
			s.replaceReservationsLocked(s.reservedPorts, nil)
			releaseReservations(reservations)
			// Restore wake-up listener if needed without clobbering the error.
			s.startListeners(true, false)
		}
		return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), err)
	}
	return s.finishReadyLocked(spec, startID, addr, ports, reservations, direct), nil
}

func (s *managed) finishReadyLocked(spec container.Spec, containerID, addr string, ports map[int]string, reservations []*portReservation, direct bool) string {
	now := time.Now()
	verified := make(map[int]time.Time, len(ports))
	for p := range ports {
		verified[p] = now
	}
	s.replaceReservationsLocked(s.reservedPorts, reservations)
	s.mu.Lock()
	s.spec = spec
	if containerID != "" {
		s.containerID = containerID
	}
	s.state, s.containerActive, s.ambiguousStart, s.specStale, s.addr, s.ports, s.portVerified, s.direct, s.err = Running, true, false, false, addr, ports, verified, direct, ""
	s.activity.SetTimeout(s.m.idleTimeout())
	s.activity.Touch()
	s.mu.Unlock()
	if direct {
		s.startCompanionListeners()
		s.startDirectWatchLocked()
	} else {
		// Ensure Barn's proxy listener is bound if service_proxy was switched
		// back from false to true after an earlier direct-mode run.
		s.startListeners(false, false)
	}
	s.m.log.Info("Service started", "service", s.Name(), "container", spec.Name, "direct", direct)
	s.tell(s.m.opts.OnStarted)
	return addr
}

func (s *managed) handleFailedStartLocked(svc Service, spec container.Spec, reservations []*portReservation, direct, wasDirect, startedThisAttempt, ambiguousStart bool, err error) error {
	reconcileCtx, reconcileCancel := context.WithTimeout(s.m.ctx, 5*time.Second)
	recID, recAddr, stillRunning, rerr := s.inspectContainer(reconcileCtx, spec.Name, svc.Engine.Port)
	reconcileCancel()
	active := stillRunning || rerr != nil || ambiguousStart
	activeDirect := wasDirect
	if active {
		switch {
		case rerr == nil && stillRunning && recAddr != "":
			activeDirect = recAddr == net.JoinHostPort(s.m.serviceHost(), strconv.Itoa(svc.Port))
		case startedThisAttempt:
			activeDirect = direct
		}
	}
	s.mu.Lock()
	s.state, s.addr, s.ports, s.portVerified, s.err = Stopped, "", nil, nil, err.Error()
	s.containerActive = active
	s.direct = active && activeDirect
	if active && rerr == nil && stillRunning && recID != "" {
		s.containerID = recID
	} else if !active {
		s.containerID = ""
	}
	s.mu.Unlock()
	if active {
		s.replaceReservationsLocked(s.reservedPorts, reservations)
		if activeDirect {
			s.startCompanionListeners()
			s.startDirectWatchLocked()
		} else {
			s.startListeners(true, false)
		}
	} else {
		s.replaceReservationsLocked(s.reservedPorts, nil)
		releaseReservations(reservations)
		s.startListeners(true, false)
	}
	return fmt.Errorf("Service %s could not be started: %w", s.Name(), err)
}

// prepareStartSpec resolves the container Spec to start for svc: bridge mode
// for standard Engines or engines without host-network support, or
// host-network mode with reserved loopback ports (proxy mode) or svc.Port
// itself (direct mode) for HostNetwork Engines. Existing reservations already
// held by s on matching ports are reused without dropping their locks.
func (s *managed) prepareStartSpec(ctx context.Context, svc Service, prev container.Spec, useHostNet, direct bool, avoid []int) (container.Spec, []*portReservation, error) {
	if !useHostNet {
		return s.m.specFor(svc, false, "", 0, 0), nil, nil
	}
	host := s.m.serviceHost()
	heldByPort := map[int]*portReservation{}
	for _, r := range s.reservedPorts {
		if r != nil && r.port != 0 {
			heldByPort[r.port] = r
		}
	}
	claimHeld := func(port int) (*portReservation, bool) {
		if r := heldByPort[port]; r != nil {
			delete(heldByPort, port)
			return r, true
		}
		return nil, false
	}
	releaseNewOnly := func(list []*portReservation) {
		for _, r := range list {
			if !slices.Contains(s.reservedPorts, r) {
				r.release()
			}
		}
	}

	var reservations []*portReservation
	var hostPort, hostWebPort int

	// Check if our own container is already running on a host-network port so
	// we reuse its live port instead of treating it as occupied and recreating
	// the running container.
	var existingPort, existingWebPort int
	if len(avoid) == 0 {
		if _, addr, running, err := s.inspectContainer(ctx, s.container, svc.Engine.Port); err == nil && running && addr != "" {
			if h, p, ok := parseHostPort(addr); ok && h == host {
				existingPort = p
			}
			if svc.Engine.WebPort != 0 {
				if _, waddr, wrunning, werr := s.inspectContainer(ctx, s.container, svc.Engine.WebPort); werr == nil && wrunning && waddr != "" {
					if wh, wp, ok := parseHostPort(waddr); ok && wh == host {
						existingWebPort = wp
					}
				}
			}
		}
	}

	if direct {
		hostPort = svc.Port
	} else {
		var r *portReservation
		var ok bool
		if existingPort >= minBackendPort && existingPort <= maxBackendPort && !containsPort(avoid, existingPort) {
			if r, ok = claimHeld(existingPort); !ok {
				r, ok = reserveSpecificBackendPort(host, existingPort, true)
			}
		}
		if !ok && prev.NetworkMode == "host" && prev.Host == host && prev.HostPort >= minBackendPort && prev.HostPort <= maxBackendPort && !containsPort(avoid, prev.HostPort) {
			if r, ok = claimHeld(prev.HostPort); !ok {
				r, ok = reserveSpecificBackendPort(host, prev.HostPort, false)
			}
		}
		if !ok {
			var err error
			r, err = reserveBackendPort(host, s.container, append(slices.Clone(avoid), svc.Port)...)
			if err != nil {
				return container.Spec{}, nil, err
			}
		}
		reservations = append(reservations, r)
		hostPort = r.port
	}
	if svc.Engine.WebPort != 0 {
		var wr *portReservation
		var ok bool
		if existingWebPort >= minBackendPort && existingWebPort <= maxBackendPort && existingWebPort != hostPort && !containsPort(avoid, existingWebPort) {
			if wr, ok = claimHeld(existingWebPort); !ok {
				wr, ok = reserveSpecificBackendPort(host, existingWebPort, true)
			}
		}
		if !ok && prev.NetworkMode == "host" && prev.Host == host && prev.HostWebPort >= minBackendPort && prev.HostWebPort <= maxBackendPort && prev.HostWebPort != hostPort && !containsPort(avoid, prev.HostWebPort) {
			if wr, ok = claimHeld(prev.HostWebPort); !ok {
				wr, ok = reserveSpecificBackendPort(host, prev.HostWebPort, false)
			}
		}
		if !ok {
			var err error
			wr, err = reserveBackendPort(host, s.container+":web", append(slices.Clone(avoid), svc.Port, hostPort)...)
			if err != nil {
				releaseNewOnly(reservations)
				return container.Spec{}, nil, err
			}
		}
		reservations = append(reservations, wr)
		hostWebPort = wr.port
	}
	return s.m.specFor(svc, true, host, hostPort, hostWebPort), reservations, nil
}

// replaceReservationsLocked updates s.reservedPorts to next and releases any
// reservations from prev that are not in next. The caller holds s.lifecycle.
func (s *managed) replaceReservationsLocked(prev, next []*portReservation) {
	for _, old := range prev {
		if old != nil && !slices.Contains(next, old) {
			old.release()
		}
	}
	s.reservedPorts = next
}

func (s *managed) releaseReservedPortsLocked() {
	releaseReservations(s.reservedPorts)
	s.reservedPorts = nil
}

// probeInterval is the ceiling on how often a starting Service is probed.
const (
	initialProbeInterval = 10 * time.Millisecond
	probeInterval        = 50 * time.Millisecond
)

// checkReadyOnce runs every readiness probe once (used during container
// adoption so a still-initializing container isn't marked Running prematurely).
func (s *managed) checkReadyOnce(ctx context.Context, svc Service, spec container.Spec, addr string, ports map[int]string) error {
	if addr == "" {
		return fmt.Errorf("port %d isn't published", spec.Port)
	}
	for _, p := range svc.Engine.Ready {
		probeAddr := addr
		if p.Kind != engine.Command && p.Port != svc.Engine.Port {
			if cached := ports[p.Port]; cached != "" {
				probeAddr = cached
			} else {
				_, published, running, rerr := s.inspectContainer(ctx, spec.Name, p.Port)
				if rerr != nil {
					return rerr
				}
				if !running || published == "" {
					return fmt.Errorf("port %d isn't published", p.Port)
				}
				probeAddr = published
				ports[p.Port] = published
			}
		}
		if err := s.probe(ctx, svc, spec, probeAddr, p); err != nil {
			return err
		}
	}
	return nil
}

// waitReady waits until every one of the Engine's readiness probes passes,
// in order, with the container's Port published at addr. Published addresses
// resolved for other container ports are recorded in ports.
func (s *managed) waitReady(ctx context.Context, svc Service, spec container.Spec, addr string, ports map[int]string) error {
	for _, p := range svc.Engine.Ready {
		delay := initialProbeInterval
		probeAddr := addr
		resolvedPort := p.Kind == engine.Command || (p.Port == svc.Engine.Port && addr != "")
		if !resolvedPort {
			if cached := ports[p.Port]; cached != "" {
				probeAddr, resolvedPort = cached, true
			}
		}
		for {
			var err error
			if !resolvedPort {
				checkPort := p.Port
				if checkPort == 0 {
					checkPort = spec.Port
				}
				_, published, running, rerr := s.inspectContainer(ctx, spec.Name, checkPort)
				switch {
				case rerr != nil:
					err = rerr
				case !running || published == "":
					err = fmt.Errorf("port %d isn't published", checkPort)
				default:
					probeAddr, resolvedPort = published, true
					ports[checkPort] = published
				}
			}
			if err == nil {
				err = s.probe(ctx, svc, spec, probeAddr, p)
			}
			if err == nil {
				// Positively confirm our container is running and maps to the
				// exact non-empty probed address before accepting network
				// readiness; never fall through on an inspection error, empty
				// address, or mismatched mapping.
				if p.Kind != engine.Command {
					checkPort := p.Port
					if checkPort == 0 {
						checkPort = spec.Port
					}
					id, pub, running, rerr := s.inspectContainer(ctx, spec.Name, checkPort)
					switch {
					case rerr != nil:
						err = rerr
					case !running:
						return fmt.Errorf("container %s: %w", spec.Name, errContainerExited)
					case pub == "" || pub != probeAddr:
						err = fmt.Errorf("container %s maps port %d to %q, not %s", spec.Name, checkPort, pub, probeAddr)
					default:
						if id != "" {
							s.mu.Lock()
							s.containerID = id
							s.mu.Unlock()
						}
						err = nil
					}
				}
				if err == nil {
					break
				}
			}
			if p.Kind != engine.Command && delay >= probeInterval {
				if _, _, running, rerr := s.inspectContainer(ctx, spec.Name, spec.Port); rerr == nil && !running {
					return fmt.Errorf("container %s: %w (last check: %v)", spec.Name, errContainerExited, err)
				}
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("it wasn't ready within %s (last check: %v)", s.m.opts.StartTimeout, err)
			case <-time.After(delay):
				if delay < probeInterval {
					delay = min(delay*2, probeInterval)
				}
			}
		}
	}
	return nil
}

// probe checks p once against addr (resolved for p.Port).
func (s *managed) probe(ctx context.Context, svc Service, spec container.Spec, addr string, p engine.Probe) error {
	if p.Kind == engine.Command {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ehost, eport, eweb := s.m.effectiveContainerAddr(svc, spec)
		cmd := svc.Engine.ExpandContainer(p.Command, svc.Version, ehost, eport, eweb)
		out, err := s.execContainer(ctx, spec.Name, s.currentContainerID(), cmd)
		if err != nil {
			return err
		}
		if out.ExitCode != 0 {
			return fmt.Errorf("%s exited with status %d: %s", p.Command[0], out.ExitCode,
				cmp.Or(strings.TrimSpace(string(out.Stderr)), strings.TrimSpace(string(out.Stdout))))
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	switch p.Kind {
	case engine.Postgres:
		return probePostgres(conn, svc.Engine.User)
	case engine.MySQL:
		return probeMySQL(conn)
	}
	r := bufio.NewReader(conn)
	switch p.Kind {
	case engine.Banner:
		line, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("reading its banner: %w", err)
		}
		if !strings.HasPrefix(line, p.Expect) {
			return fmt.Errorf("its banner is %q, not %s…", strings.TrimSpace(line), p.Expect)
		}
	case engine.RedisPing:
		if _, err := io.WriteString(conn, "PING\r\n"); err != nil {
			return err
		}
		line, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("PING: %w", err)
		}
		if strings.HasPrefix(line, "-LOADING") || !(strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")) {
			return fmt.Errorf("PING: %s", strings.TrimSpace(line))
		}
	case engine.HTTP:
		if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.0\r\nHost: localhost\r\n\r\n", p.Path); err != nil {
			return err
		}
		resp, err := http.ReadResponse(r, nil)
		if err != nil {
			return fmt.Errorf("GET %s: %w", p.Path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != p.Status {
			return fmt.Errorf("GET %s: %s, want %d", p.Path, resp.Status, p.Status)
		}
	}
	return nil
}

// startDirectWatchLocked watches a running direct-mode container so that if
// it exits externally (e.g. `podman kill`), Barn transitions it to Stopped
// and restores its wake-up listener. The caller holds s.lifecycle.
func (s *managed) startDirectWatchLocked() {
	s.stopDirectWatchLocked()
	s.m.mu.RLock()
	closed := s.m.closed
	if closed {
		s.m.mu.RUnlock()
		return
	}
	wctx, cancel := context.WithCancel(s.m.ctx)
	s.watchGen++
	gen := s.watchGen
	s.watchCancel = cancel
	s.m.wg.Add(1)
	s.m.mu.RUnlock()

	go func() {
		defer s.m.wg.Done()
		defer cancel()
		ticker := time.NewTicker(directWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-ticker.C:
			}
			svc, spec := s.current()
			id, pub, running, err := s.inspectContainer(wctx, spec.Name, spec.Port)
			if err != nil {
				continue
			}
			if running {
				// If a direct container with a matching spec finished
				// initializing after an earlier Up timeout or adoption,
				// promote it to Running so status and idle-stop track it
				// normally. Never promote a container whose spec was rejected.
				s.mu.Lock()
				needsPromote := s.state != Running && s.containerActive && !s.specStale && s.direct && s.startOp == nil && !s.unserved
				s.mu.Unlock()
				if needsPromote && pub != "" {
					if s.lockLifecycleCtx(wctx) != nil {
						return
					}
					if wctx.Err() == nil && s.watchGen == gen {
						s.mu.Lock()
						stillNeeds := s.state != Running && s.containerActive && !s.specStale && s.direct && s.startOp == nil && !s.unserved
						svc, spec = s.Service, s.spec
						s.mu.Unlock()
						if stillNeeds {
							probeCtx, pcancel := context.WithTimeout(wctx, 2*time.Second)
							specOK := true
							if sc, ok := s.m.opts.Engine.(container.SpecChecker); ok {
								matches, merr := sc.SpecMatches(probeCtx, spec)
								specOK = merr == nil && matches
							}
							var rerr error
							ports := map[int]string{spec.Port: pub}
							if specOK {
								if spec.NetworkMode == "host" && svc.Engine.WebPort != 0 && spec.HostWebPort != 0 {
									ports[svc.Engine.WebPort] = net.JoinHostPort(spec.Host, strconv.Itoa(spec.HostWebPort))
								}
								rerr = s.checkReadyOnce(probeCtx, svc, spec, pub, ports)
							}
							pcancel()
							if specOK && rerr == nil {
								now := time.Now()
								verified := make(map[int]time.Time, len(ports))
								for p := range ports {
									verified[p] = now
								}
								s.mu.Lock()
								if id != "" {
									s.containerID = id
								}
								s.state, s.addr, s.ports, s.portVerified, s.err = Running, pub, ports, verified, ""
								s.ambiguousStart, s.unsettledUntil = false, time.Time{}
								s.activity.SetTimeout(s.m.idleTimeout())
								s.activity.Touch()
								s.mu.Unlock()
								s.tell(s.m.opts.OnStarted)
							}
						}
					}
					s.unlockLifecycle()
				}
				continue
			}
			if s.lockLifecycleCtx(wctx) != nil {
				return
			}
			if wctx.Err() != nil || s.watchGen != gen {
				s.unlockLifecycle()
				return
			}
			// Re-verify container liveness under s.lifecycle so a delayed
			// check can never invalidate a newly restarted container.
			_, spec = s.current()
			_, _, runningNow, rerr := s.inspectContainer(wctx, spec.Name, spec.Port)
			if rerr != nil || runningNow {
				s.unlockLifecycle()
				continue
			}
			s.mu.Lock()
			stillDirect := (s.state == Running || s.containerActive) && s.direct && s.startOp == nil && !s.unserved
			if stillDirect {
				s.state, s.containerActive, s.specStale, s.containerID, s.addr, s.ports, s.portVerified, s.direct = Stopped, false, false, "", "", nil, nil, false
			}
			s.mu.Unlock()
			if !stillDirect {
				s.unlockLifecycle()
				return
			}
			s.releaseReservedPortsLocked()
			bound := s.startListeners(false, false)
			s.unlockLifecycle()
			s.m.log.Info("direct Service container exited; restored wake-up listener", "service", s.Name(), "bound", bound)
			if bound {
				return
			}
			// Port was still settling; keep retrying listener restoration until
			// bound or stopped/unserved/superseded.
			for !bound {
				select {
				case <-wctx.Done():
					return
				case <-ticker.C:
				}
				if s.lockLifecycleCtx(wctx) != nil {
					return
				}
				if wctx.Err() != nil || s.watchGen != gen {
					s.unlockLifecycle()
					return
				}
				s.mu.Lock()
				if s.unserved || s.state != Stopped || s.containerActive {
					s.mu.Unlock()
					s.unlockLifecycle()
					return
				}
				s.mu.Unlock()
				bound = s.startListeners(false, false)
				s.unlockLifecycle()
			}
			return
		}
	}()
}

func (s *managed) stopDirectWatchLocked() {
	s.watchGen++
	if s.watchCancel != nil {
		s.watchCancel()
		s.watchCancel = nil
	}
}

// goIdle is called by the Activity Tracker once the Service has had no
// connections and no Worktree using it for its idle timeout.
func (s *managed) goIdle() {
	if s.m.ctx.Err() != nil {
		return
	}
	if s.lockLifecycleCtx(s.m.ctx) != nil {
		return
	}
	defer s.unlockLifecycle()
	s.mu.Lock()
	running, direct, port := s.state == Running, s.direct, s.Service.Port
	s.mu.Unlock()
	if !running {
		return
	}
	if direct {
		active, ok := hasEstablishedTCP(s.m.serviceHost(), port)
		if active || !ok {
			// Clients are connected directly to the container on port, or the
			// socket table couldn't be read: fail conservatively and defer idle.
			s.activity.Touch()
			return
		}
	}
	if err := s.stopLocked(s.m.ctx, Idle); err != nil {
		s.m.log.Error("stopping idle Service", "service", s.Name(), "err", err)
		return
	}
}

// ErrNotActive is what stopping a Service fails with, along with why, if the
// container engine is unavailable but Barn had no container of the Service
// running or starting: there was nothing to stop, as far as Barn knows.
var ErrNotActive = errors.New("Service wasn't active")

// notActiveError adds ErrNotActive to an error without changing its message.
type notActiveError struct{ error }

func (e notActiveError) Unwrap() []error { return []error{ErrNotActive, e.error} }

// stop stops the container, if it is running or starting, and leaves the
// Service in state.
func (s *managed) stop(ctx context.Context, state string) error {
	s.lockLifecycle()
	defer s.unlockLifecycle()
	// Checked holding s.lifecycle: a start that held it until now made the
	// Service active.
	active := s.isActive()
	err := s.stopLocked(ctx, state)
	if err != nil && !active && errors.Is(err, container.ErrUnavailable) {
		return notActiveError{err}
	}
	return err
}

// unsettledLocked reports whether a start the engine never confirmed may
// still take effect. The caller holds s.mu.
func (s *managed) unsettledLocked() bool {
	return time.Now().Before(s.unsettledUntil)
}

// settleStartLocked waits for a start the engine never confirmed to take
// effect, and stops the container if it does. It reports false if ctx ends
// first, or the engine can't tell. The caller holds s.lifecycle, and has
// stopped the container once already.
func (s *managed) settleStartLocked(ctx, stopCtx context.Context, name, containerID string, port int) (bool, error) {
	var lastErr error
	for {
		s.mu.Lock()
		left := time.Until(s.unsettledUntil)
		s.mu.Unlock()
		if left <= 0 {
			return lastErr == nil, lastErr
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(left, startSettleInterval)):
		}
		var running bool
		_, _, running, lastErr = s.inspectContainer(stopCtx, name, port)
		if lastErr == nil && running {
			err := s.stopContainer(stopCtx, name, containerID)
			return err == nil, err
		}
	}
}

// stopLocked is stop for a caller holding s.lifecycle.
func (s *managed) stopLocked(ctx context.Context, state string) error {
	// Wait for any in-flight Engine.Start to finish within ctx (or a short
	// grace period when ctx has no deadline) before cancelling it, so an
	// accepted HTTP /start completes before we stop the container instead of
	// racing ahead of Stop.
	s.mu.Lock()
	op := s.startOp
	s.mu.Unlock()
	if op != nil {
		waitCtx := ctx
		var waitCancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			waitCtx, waitCancel = context.WithTimeout(ctx, min(s.m.opts.StartTimeout, 5*time.Second))
		}
		select {
		case <-op.done:
		case <-waitCtx.Done():
			op.cancel()
			<-op.done
		}
		if waitCancel != nil {
			waitCancel()
		}
		s.collectStartLocked(op)
	}

	s.mu.Lock()
	wasUp := s.state == Running
	wasDirect := s.direct
	unserved := s.unserved
	specName, specPort := s.spec.Name, s.spec.Port
	containerID := s.containerID
	unsettled := s.unsettledLocked()
	s.mu.Unlock()
	if !wasUp && state == Idle {
		return nil
	}
	if state == Stopped {
		s.activity.Reset()
		s.closeConns()
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), container.StopTimeout+20*time.Second)
	defer cancel()
	if unsettled {
		if _, _, running, err := s.inspectContainer(stopCtx, specName, specPort); err == nil && running {
			unsettled = false // the start took effect: stopping it now is final
		}
	}
	if err := s.stopContainer(stopCtx, specName, containerID); err != nil {
		// Keep monitoring and current state intact when Stop fails so a
		// running direct container does not lose its liveness watchdog. A
		// start that was in flight had none yet: it also restores the
		// wake-up listener if the container never ran.
		if wasDirect && !unserved && s.watchCancel == nil {
			s.startCompanionListeners()
			s.startDirectWatchLocked()
		}
		return fmt.Errorf("stopping Service %s: %w", s.Name(), err)
	}
	if unsettled {
		settleCtx := ctx
		if s.m.ctx.Err() != nil {
			settleCtx = stopCtx // the last chance to stop it
		}
		if settled, err := s.settleStartLocked(settleCtx, stopCtx, specName, containerID, specPort); !settled {
			// It isn't running, but may still start: keep its port
			// reservations and keep tracking it, so the next stop or
			// Manager.Close settles it, but accept connections meanwhile.
			s.stopDirectWatchLocked()
			s.mu.Lock()
			s.state, s.containerActive, s.ambiguousStart, s.addr, s.ports, s.portVerified, s.direct = state, false, true, "", nil, nil, false
			s.mu.Unlock()
			if wasDirect && !unserved {
				s.startListeners(false, false)
			}
			return fmt.Errorf("stopping Service %s while its start was still in flight: %w", s.Name(), err)
		}
	}
	s.stopDirectWatchLocked()
	s.releaseReservedPortsLocked()
	s.mu.Lock()
	s.state, s.containerActive, s.ambiguousStart, s.specStale, s.containerID, s.addr, s.ports, s.portVerified, s.direct = state, false, false, false, "", "", nil, nil, false
	s.unsettledUntil = time.Time{}
	s.mu.Unlock()
	if wasDirect && !unserved && s.m.ctx.Err() == nil {
		s.startListeners(false, false)
	}
	if wasUp {
		s.m.log.Info("Service stopped", "service", s.Name(), "state", state)
		s.tell(s.m.opts.OnStopped)
	}
	return nil
}

// tell calls f, Options.OnStarted or OnStopped, with the Service's status, if
// it is set. The caller holds s.lifecycle.
func (s *managed) tell(f func(Status)) {
	if f != nil {
		f(s.status())
	}
}

func (s *managed) untrack(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
}

func (s *managed) closeConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.Close()
	}
}

// splice copies both ways until both directions are done, passing on each
// half-close. One direction runs on the calling goroutine to halve goroutine
// creation per proxied TCP connection.
func splice(client, backend net.Conn) {
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if tc, ok := dst.(interface{ CloseWrite() error }); ok {
			tc.CloseWrite()
		} else {
			dst.Close()
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		cp(backend, client)
	}()
	cp(client, backend)
	<-done
}
