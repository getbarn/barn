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
	opts   Options
	log    *slog.Logger
	ctx    context.Context // cancelled by Close
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.RWMutex
	services map[string]*managed // by Name
	closed   bool
}

// New returns a Manager serving no Services yet.
func New(opts Options) *Manager {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	opts.Prefix = cmp.Or(opts.Prefix, "barn")
	opts.StartTimeout = cmp.Or(opts.StartTimeout, DefaultStartTimeout)
	m := &Manager{opts: opts, log: opts.Log, services: map[string]*managed{}}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m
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

	// lifecycle serialises starting and stopping the container.
	lifecycle     sync.Mutex
	reservedPorts []*portReservation
	watchCancel   context.CancelFunc

	mu           sync.Mutex
	state        string
	addr         string            // the container's published address while Running
	ports        map[int]string    // container port → published host address while Running
	portVerified map[int]time.Time // container port → wall-clock time last confirmed running
	direct       bool              // true while container itself holds Service.Port (--network=host direct mode)
	err          string
	conns        map[net.Conn]bool
	// unserved is set once Unserve stops serving it: nothing may start
	// its container again.
	unserved bool
}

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
	s := &managed{Service: svc, m: m, spec: spec, name: svc.Name(), container: spec.Name, state: Stopped, conns: map[net.Conn]bool{}}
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
	if needExtras && (!needPrimary || primary != nil) {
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
// Barn falls back to bridge port publishing automatically.
func (m *Manager) hostNetwork(ctx context.Context, svc Service) bool {
	if !svc.Engine.HostNetwork {
		return false
	}
	if hns, ok := m.opts.Engine.(container.HostNetworkSupport); ok {
		return hns.SupportsHostNetwork(ctx)
	}
	return true
}

// useProxy reports whether Barn should proxy TCP traffic to svc instead of
// letting the container bind svc.Port directly in host-network mode.
func (m *Manager) useProxy(svc Service) bool {
	if !svc.Engine.HostNetwork {
		return true
	}
	return m.opts.Proxy == nil || m.opts.Proxy()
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
		spec.Env = e.ContainerEnvFor(svc.Version, host, hostPort, hostWebPort)
		spec.Cmd = e.ContainerCmdFor(svc.Version, host, hostPort, hostWebPort)
	} else if e.HostNetwork {
		// Bridge-mode fallback for a HostNetwork Engine (e.g. Docker Desktop
		// or older Rootless Docker): bind all interfaces inside the container
		// on the Engine's standard ports so Docker publishes them on loopback.
		spec.Env = e.ContainerEnvFor(svc.Version, "0.0.0.0", e.Port, e.WebPort)
		spec.Cmd = e.ContainerCmdFor(svc.Version, "0.0.0.0", e.Port, e.WebPort)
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
	if running, err := s.fastRunning(); err != nil {
		return container.Output{}, err
	} else if running {
		out, err := m.opts.Engine.Exec(ctx, s.container, cmd)
		// Retry only when the engine positively reports the container was not
		// running (so cmd never started); never re-execute on post-start or
		// ambiguous errors that could duplicate destructive DB/bucket commands.
		if err == nil || !errors.Is(err, container.ErrNotRunning) || ctx.Err() != nil {
			return out, err
		}
		if _, err := s.ensure(ctx, true); err != nil {
			return container.Output{}, err
		}
		return m.opts.Engine.Exec(ctx, s.container, cmd)
	}
	if _, err := s.ensure(ctx, false); err != nil {
		return container.Output{}, err
	}
	return m.opts.Engine.Exec(ctx, s.container, cmd)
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
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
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
		published, running, err := m.opts.Engine.Running(ctx, s.container, port)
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
// that is running.
func (m *Manager) Close(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	all := make([]*managed, 0, len(m.services))
	for _, s := range m.services {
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
		if s.status().State == Running {
			wg.Go(func() { s.stop(ctx, Stopped) })
		}
	}
	wg.Wait()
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

// prepare adopts the container if it is already running, so it goes Idle,
// and otherwise pulls its image outside s.lifecycle.
func (s *managed) prepare() {
	ctx := s.m.ctx
	var pullImage string

	s.lifecycle.Lock()
	s.mu.Lock()
	if s.unserved || s.state != Stopped {
		s.mu.Unlock()
		s.lifecycle.Unlock()
		return
	}
	svc, spec := s.Service, s.spec
	s.mu.Unlock()

	addr, running, err := s.m.opts.Engine.Running(ctx, s.container, spec.Port)
	if err != nil {
		s.lifecycle.Unlock()
		s.m.log.Warn("checking Service", "service", s.Name(), "err", err)
		return
	}
	if running {
		now := time.Now()
		ports := map[int]string{spec.Port: addr}
		verified := map[int]time.Time{spec.Port: now}
		directAddr := net.JoinHostPort(s.m.serviceHost(), strconv.Itoa(svc.Port))
		adoptedDirect := addr == directAddr
		adoptedSpec := spec
		var reservations []*portReservation
		if svc.Engine.HostNetwork {
			if host, port, ok := parseHostPort(addr); ok && host == s.m.serviceHost() && (adoptedDirect || (port >= minBackendPort && port <= maxBackendPort)) {
				var webPort int
				if svc.Engine.WebPort != 0 {
					if waddr, wrunning, werr := s.m.opts.Engine.Running(ctx, s.container, svc.Engine.WebPort); werr == nil && wrunning && waddr != "" {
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

		s.mu.Lock()
		adopted := !s.unserved && s.state == Stopped
		if adopted {
			s.state, s.addr, s.ports, s.portVerified, s.direct = Running, addr, ports, verified, adoptedDirect
			s.spec = adoptedSpec
			if adoptedDirect {
				s.err = ""
			}
		}
		s.mu.Unlock()
		if adopted {
			s.reservedPorts = reservations
			if adoptedDirect {
				s.closePrimaryListener()
				s.startDirectWatchLocked()
			}
			s.lifecycle.Unlock()
			s.activity.Touch()
			return
		}
		releaseReservations(reservations)
		s.lifecycle.Unlock()
		return
	}
	pullImage = spec.Image
	s.lifecycle.Unlock()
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

// fastRunning reports whether s is believed Running, without taking
// s.lifecycle or querying the container engine.
func (s *managed) fastRunning() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unserved {
		return false, fmt.Errorf("Service %s is no longer served", s.Name())
	}
	return s.state == Running, nil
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
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	return s.ensureLocked(ctx, verify)
}

// ensureLocked is ensure for a caller holding s.lifecycle.
func (s *managed) ensureLocked(ctx context.Context, verify bool) (string, error) {
	s.mu.Lock()
	running, addr, unserved := s.state == Running, s.addr, s.unserved
	verifiedAt := s.portVerified[s.spec.Port]
	specName, specPort := s.spec.Name, s.spec.Port
	s.mu.Unlock()
	if unserved {
		return "", fmt.Errorf("Service %s is no longer served", s.Name())
	}
	if running {
		if !verify && addr != "" && time.Since(verifiedAt) < forwardVerifyTTL {
			return addr, nil
		}
		// Check with the engine rather than trusting the address: the
		// container may have been stopped or restarted behind Barn's
		// back, and its old port taken by something else. If the engine
		// can't say, the address is still the best guess.
		now, ok, err := s.m.opts.Engine.Running(ctx, specName, specPort)
		switch {
		case err != nil:
			return addr, nil
		case ok:
			ts := time.Now()
			s.mu.Lock()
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
	s.stopDirectWatchLocked()
	s.releaseReservedPortsLocked()
	s.mu.Lock()
	s.state = Starting
	svc := s.Service
	prevSpec := s.spec
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, s.m.opts.StartTimeout)
	defer cancel()
	useHostNet := s.m.hostNetwork(ctx, svc)
	direct := useHostNet && !s.m.useProxy(svc)

	var avoid []int
	var spec container.Spec
	var reservations []*portReservation
	var ports map[int]string
	var err error
	var startedContainer bool

	for attempt := range 2 {
		spec, reservations, err = s.prepareStartSpec(ctx, svc, prevSpec, useHostNet, direct, avoid)
		if err != nil {
			break
		}
		if direct {
			// Release Barn's primary IPv4 wake-up listener on svc.Port so the
			// container can bind svc.Port directly (--network=host) with zero
			// proxy hops, while keeping any IPv6 companion listener forwarding.
			s.closePrimaryListener()
		}
		s.mu.Lock()
		s.spec = spec
		s.mu.Unlock()
		startedContainer = false
		if spec.Image == "" {
			_, err = svc.Engine.ImageRef(svc.Version)
		} else {
			addr, err = s.m.opts.Engine.Start(ctx, spec)
			if err == nil {
				startedContainer = true
			}
		}
		ports = map[int]string{spec.Port: addr}
		if err == nil && spec.NetworkMode == "host" && svc.Engine.WebPort != 0 && spec.HostWebPort != 0 {
			ports[svc.Engine.WebPort] = net.JoinHostPort(spec.Host, strconv.Itoa(spec.HostWebPort))
		}
		if err == nil {
			err = s.waitReady(ctx, spec, addr, ports)
		}
		if err == nil {
			break
		}
		// Clean up a container that started but failed readiness (e.g. timed
		// out or exited) so it doesn't hold direct ports or leak behind Barn.
		if startedContainer {
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), container.StopTimeout+5*time.Second)
			_ = s.m.opts.Engine.Stop(stopCtx, spec.Name)
			stopCancel()
		}
		releaseReservations(reservations)
		reservations = nil
		// If a newly allocated proxied host-network port conflicted (either
		// during Start bind or causing the container to exit immediately),
		// retry once on a fresh backend port.
		bindConflict := errors.Is(err, errContainerExited) || errors.Is(err, syscall.EADDRINUSE) ||
			strings.Contains(strings.ToLower(err.Error()), "address already in use")
		if attempt == 0 && !direct && useHostNet && bindConflict && ctx.Err() == nil {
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

	s.mu.Lock()
	if err != nil {
		s.state, s.addr, s.ports, s.portVerified, s.direct, s.err = Stopped, "", nil, nil, false, err.Error()
		s.mu.Unlock()
		if direct {
			// Restore wake-up listener without clobbering the start error.
			s.startListeners(true, false)
		}
		return "", fmt.Errorf("Service %s could not be started: %w", s.Name(), err)
	}
	now := time.Now()
	verified := make(map[int]time.Time, len(ports))
	for p := range ports {
		verified[p] = now
	}
	s.reservedPorts = reservations
	s.state, s.addr, s.ports, s.portVerified, s.direct, s.err = Running, addr, ports, verified, direct, ""
	s.activity.SetTimeout(s.m.idleTimeout())
	s.activity.Touch()
	s.mu.Unlock()
	if direct {
		s.startDirectWatchLocked()
	}
	s.m.log.Info("Service started", "service", s.Name(), "container", spec.Name, "direct", direct)
	s.tell(s.m.opts.OnStarted)
	return addr, nil
}

// prepareStartSpec resolves the container Spec to start for svc: bridge mode
// for standard Engines or engines without host-network support, or
// host-network mode with reserved loopback ports (proxy mode) or svc.Port
// itself (direct mode) for HostNetwork Engines.
func (s *managed) prepareStartSpec(ctx context.Context, svc Service, prev container.Spec, useHostNet, direct bool, avoid []int) (container.Spec, []*portReservation, error) {
	if !useHostNet {
		return s.m.specFor(svc, false, "", 0, 0), nil, nil
	}
	host := s.m.serviceHost()
	var reservations []*portReservation
	var hostPort, hostWebPort int

	// Check if our own container is already running on a host-network port so
	// we reuse its live port instead of treating it as occupied and recreating
	// the running container.
	var existingPort, existingWebPort int
	if len(avoid) == 0 {
		if addr, running, err := s.m.opts.Engine.Running(ctx, s.container, svc.Engine.Port); err == nil && running && addr != "" {
			if h, p, ok := parseHostPort(addr); ok && h == host {
				existingPort = p
			}
			if svc.Engine.WebPort != 0 {
				if waddr, wrunning, werr := s.m.opts.Engine.Running(ctx, s.container, svc.Engine.WebPort); werr == nil && wrunning && waddr != "" {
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
			r, ok = reserveSpecificBackendPort(host, existingPort, true)
		}
		if !ok && prev.NetworkMode == "host" && prev.Host == host && prev.HostPort >= minBackendPort && prev.HostPort <= maxBackendPort && !containsPort(avoid, prev.HostPort) {
			r, ok = reserveSpecificBackendPort(host, prev.HostPort, false)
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
			wr, ok = reserveSpecificBackendPort(host, existingWebPort, true)
		}
		if !ok && prev.NetworkMode == "host" && prev.Host == host && prev.HostWebPort >= minBackendPort && prev.HostWebPort <= maxBackendPort && prev.HostWebPort != hostPort && !containsPort(avoid, prev.HostWebPort) {
			wr, ok = reserveSpecificBackendPort(host, prev.HostWebPort, false)
		}
		if !ok {
			var err error
			wr, err = reserveBackendPort(host, s.container+":web", append(slices.Clone(avoid), svc.Port, hostPort)...)
			if err != nil {
				releaseReservations(reservations)
				return container.Spec{}, nil, err
			}
		}
		reservations = append(reservations, wr)
		hostWebPort = wr.port
	}
	return s.m.specFor(svc, true, host, hostPort, hostWebPort), reservations, nil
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

// waitReady waits until every one of the Engine's readiness probes passes,
// in order, with the container's Port published at addr. Published addresses
// resolved for other container ports are recorded in ports.
func (s *managed) waitReady(ctx context.Context, spec container.Spec, addr string, ports map[int]string) error {
	for _, p := range s.Engine.Ready {
		delay := initialProbeInterval
		probeAddr := addr
		resolvedPort := p.Kind == engine.Command || p.Port == s.Engine.Port
		if !resolvedPort {
			if cached := ports[p.Port]; cached != "" {
				probeAddr, resolvedPort = cached, true
			}
		}
		for {
			var err error
			if !resolvedPort {
				published, running, rerr := s.m.opts.Engine.Running(ctx, spec.Name, p.Port)
				switch {
				case rerr != nil:
					err = rerr
				case !running || published == "":
					err = fmt.Errorf("port %d isn't published", p.Port)
				default:
					probeAddr, resolvedPort = published, true
					ports[p.Port] = published
				}
			}
			if err == nil {
				err = s.probe(ctx, spec, probeAddr, p)
			}
			if err == nil {
				// Confirm our container is actually running before accepting a
				// network probe so a crashed container can never mistake an
				// unrelated listener on the same port for itself.
				if p.Kind != engine.Command {
					_, running, rerr := s.m.opts.Engine.Running(ctx, spec.Name, spec.Port)
					if rerr == nil && !running {
						return fmt.Errorf("container %s: %w", spec.Name, errContainerExited)
					}
				}
				break
			}
			if p.Kind != engine.Command && delay >= probeInterval {
				if _, running, rerr := s.m.opts.Engine.Running(ctx, spec.Name, spec.Port); rerr == nil && !running {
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
func (s *managed) probe(ctx context.Context, spec container.Spec, addr string, p engine.Probe) error {
	if p.Kind == engine.Command {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		cmd := s.Engine.ExpandContainer(p.Command, s.Version, spec.Host, spec.HostPort, spec.HostWebPort)
		out, err := s.m.opts.Engine.Exec(ctx, spec.Name, cmd)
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
		return probePostgres(conn, s.Engine.User)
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
			_, spec := s.current()
			_, running, err := s.m.opts.Engine.Running(wctx, spec.Name, spec.Port)
			if err != nil || running {
				continue
			}
			s.lifecycle.Lock()
			s.mu.Lock()
			stillDirect := s.state == Running && s.direct && !s.unserved
			if stillDirect {
				s.state, s.addr, s.ports, s.portVerified, s.direct = Stopped, "", nil, nil, false
			}
			s.mu.Unlock()
			if !stillDirect {
				s.lifecycle.Unlock()
				return
			}
			s.releaseReservedPortsLocked()
			bound := s.startListeners(false, false)
			s.lifecycle.Unlock()
			s.m.log.Info("direct Service container exited; restored wake-up listener", "service", s.Name(), "bound", bound)
			if bound {
				return
			}
			// Port was still settling; keep retrying listener restoration until
			// bound or stopped/unserved.
			for !bound {
				select {
				case <-wctx.Done():
					return
				case <-ticker.C:
				}
				s.lifecycle.Lock()
				s.mu.Lock()
				if s.unserved || s.state != Stopped {
					s.mu.Unlock()
					s.lifecycle.Unlock()
					return
				}
				s.mu.Unlock()
				bound = s.startListeners(false, false)
				s.lifecycle.Unlock()
			}
			return
		}
	}()
}

func (s *managed) stopDirectWatchLocked() {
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
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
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

// stop stops the container, if it is running or starting, and leaves the
// Service in state.
func (s *managed) stop(ctx context.Context, state string) error {
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	return s.stopLocked(ctx, state)
}

// stopLocked is stop for a caller holding s.lifecycle.
func (s *managed) stopLocked(ctx context.Context, state string) error {
	s.stopDirectWatchLocked()
	s.mu.Lock()
	wasUp := s.state == Running
	wasDirect := s.direct
	unserved := s.unserved
	specName := s.spec.Name
	s.mu.Unlock()
	if !wasUp && state == Idle {
		return nil
	}
	if state == Stopped {
		s.activity.Reset()
		s.closeConns()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), container.StopTimeout+20*time.Second)
	defer cancel()
	if err := s.m.opts.Engine.Stop(ctx, specName); err != nil {
		return fmt.Errorf("stopping Service %s: %w", s.Name(), err)
	}
	s.releaseReservedPortsLocked()
	s.mu.Lock()
	s.state, s.addr, s.ports, s.portVerified, s.direct = state, "", nil, nil, false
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
