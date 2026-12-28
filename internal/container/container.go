// Package container is the container engine: the one way Barn runs
// containers (for Services). It is one of the two things the spec's Seam 1
// lets tests swap; package containertest has the fake.
//
// The real engine (Docker) speaks the Docker Engine API over a Unix socket,
// which both Docker and rootless Podman serve (ADR-0005). It is plain
// net/http pinned to API v1.44, the newest version Podman's compatible API
// accepts, rather than the moby client: see spike-5-lazy-tcp.md.
package container

import (
	"context"
	"errors"
	"strings"
)

// Engine runs containers.
type Engine interface {
	// Pull makes sure image is available locally, pulling it if it isn't.
	Pull(ctx context.Context, image string) error
	// Start makes the container described by spec run: it creates it if
	// it doesn't exist (pulling the image first if needed) and starts it if
	// it isn't running. A container that exists but was created from
	// another image than spec.Image is removed and created again from
	// spec.Image, keeping its volume (and so its data): that is how a
	// Service moves to a new image. It returns the host address
	// ("127.0.0.1:<port>") that spec.Port is published on, which may change
	// on every start.
	//
	// The container may not be ready when Start returns: the published
	// port can accept connections before anything listens inside.
	//
	// An error wrapping ErrStartUnconfirmed means the engine was asked to
	// start the container and never answered, so it may still start. After
	// any other error, including ctx's, a container that isn't running
	// stays that way.
	Start(ctx context.Context, spec Spec) (addr string, err error)
	// Stop stops the named container if it is running. A container that
	// doesn't exist is not an error.
	Stop(ctx context.Context, name string) error
	// Running reports whether the named container exists and is running,
	// and if so the host address its port is published on.
	Running(ctx context.Context, name string, port int) (addr string, running bool, err error)
	// Exec runs cmd (no shell: cmd[0] is the program) in the named running
	// container, as the container's own user, and waits for it to exit.
	// A command that runs and fails is not an error: its Output says how
	// it exited. An error means it couldn't be run, such as the container
	// not running.
	Exec(ctx context.Context, name string, cmd []string) (Output, error)
}

// Output is what a command run in a container (Engine.Exec) printed, and
// how it exited.
type Output struct {
	Stdout, Stderr []byte
	ExitCode       int
}

// Spec describes a container.
type Spec struct {
	// Name is the container's name, unique on the engine.
	Name string
	// Image is a fully qualified image reference, such as
	// "docker.io/library/redis:7": Podman's short-name resolution can
	// prompt or fail.
	Image  string
	Cmd    []string
	Env    []string
	Labels map[string]string
	// Port is the container's TCP port. It is published on the host's
	// loopback only, on a port the engine picks.
	Port int
	// ExtraPorts are more container ports, published like Port; Running
	// gives their host addresses.
	ExtraPorts []int
	// NetworkMode, when set (e.g. "host"), overrides the container engine's
	// default bridge networking. In "host" mode the container binds Host
	// directly on HostPort (and HostWebPort for ExtraPorts[0] when set)
	// with no PortBindings or rootlessport proxy hop.
	NetworkMode string
	Host        string
	HostPort    int
	HostWebPort int
	// Volume is a named volume mounted at VolumeTarget, so data survives
	// the container being stopped (or re-created).
	Volume       string
	VolumeTarget string
}

// Repository is image's repository, without its tag or digest:
// "docker.io/library/redis" for "docker.io/library/redis:7" or
// "docker.io/library/redis@sha256:…". A registry's port is kept.
func Repository(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		return image[:i]
	}
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		return image[:i]
	}
	return image
}

// HostNetworkSupport is optionally implemented by an Engine to report
// whether --network=host containers share Barn's host loopback namespace.
// Native Linux Docker, Rootless Docker >= 29.5, and Linux Podman do;
// Docker Desktop (including WSL2) and older Rootless Docker do not, so Barn
// falls back to bridge port publishing there. An error means the engine's
// capabilities could not be determined (and callers must not assume bridge
// fallback or cache the error).
type HostNetworkSupport interface {
	SupportsHostNetwork(ctx context.Context) (bool, error)
}

// SpecChecker is optionally implemented by an Engine to report whether an
// existing Barn-managed container matches spec's image and runtime config
// fingerprint (used when adopting a container left running across restarts).
type SpecChecker interface {
	SpecMatches(ctx context.Context, spec Spec) (bool, error)
}

// VerifiedEngine is optionally implemented by an Engine that binds start,
// inspection, execution, and stop operations to an inspected container ID
// and expected Barn Service ownership label (dev.getbarn.service).
type VerifiedEngine interface {
	StartVerified(ctx context.Context, spec Spec) (id, addr string, err error)
	InspectService(ctx context.Context, name, expectedService string, port int) (id, addr string, running bool, err error)
	ExecVerified(ctx context.Context, name, expectedID, expectedService string, cmd []string) (Output, error)
	StopVerified(ctx context.Context, name, expectedID, expectedService string) error
}

// ErrUnavailable means no container engine could be reached.
var ErrUnavailable = errors.New("no container engine is available")

// ErrStartUnconfirmed means the engine was asked to start a container but the
// answer was lost (the connection broke, or the caller stopped waiting), so
// the container may still start after Start returned.
var ErrStartUnconfirmed = errors.New("the container engine didn't confirm the start")

// ErrNotRunning means the container does not exist or is not running, so an
// Exec command definitely never started.
var ErrNotRunning = errors.New("container is not running")
