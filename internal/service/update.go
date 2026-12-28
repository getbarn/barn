package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/getbarn/barn/internal/container"
)

// Update serves the Service svc names, which is served already, with svc's
// Engine manifest from now on, as when its Engine's Plugin is updated. Its
// port, volume and container name are keyed by its version, so they stay.
//
// When the container spec changes (such as a new image, flags, or network
// mode), a running container is stopped so its next start creates it again
// with its volume and data preserved (container.Engine.Start). A new image
// is pulled in the background so that start doesn't wait for a download.
func (m *Manager) Update(ctx context.Context, svc Service) error {
	s, ok := m.lookup(svc.Name())
	if !ok {
		return fmt.Errorf("no Service %s", svc.Name())
	}
	s.lifecycle.Lock()
	defer s.lifecycle.Unlock()
	s.mu.Lock()
	svc.Port = s.Service.Port // it listens there already
	prev := s.spec
	active := s.state == Running || s.containerActive || s.startOp != nil
	s.mu.Unlock()

	useHostNet, err := m.hostNetwork(ctx, svc)
	if err != nil {
		return fmt.Errorf("checking host networking for Service %s: %w", s.Name(), err)
	}
	var spec container.Spec
	if useHostNet && prev.NetworkMode == "host" {
		// Compare using the container's current allocated host/ports so an
		// unchanged Engine manifest doesn't look different from a running
		// host-network container whose backend ports came from the pool.
		spec = m.specFor(svc, true, prev.Host, prev.HostPort, prev.HostWebPort)
	} else {
		spec = m.specFor(svc, useHostNet, "", 0, 0)
	}

	imageChanged := spec.Image != prev.Image
	changed := imageChanged || containerSpecChanged(prev, spec)
	if !changed {
		s.mu.Lock()
		s.Service, s.spec = svc, spec
		s.mu.Unlock()
		return nil
	}
	if imageChanged {
		m.mu.Lock()
		if !m.closed {
			m.wg.Go(func() { s.pull(spec.Image) })
		}
		m.mu.Unlock()
	}
	if active {
		m.log.Info("stopping Service to apply updated container spec", "service", s.Name(), "image", spec.Image)
		if err := s.stopLocked(ctx, Stopped); err != nil {
			// Leave the previous Service/spec intact so a subsequent update
			// retry still sees the spec change and stops the container cleanly.
			return err
		}
	}
	s.mu.Lock()
	s.Service, s.spec = svc, spec
	s.mu.Unlock()
	return nil
}

func containerSpecChanged(a, b container.Spec) bool {
	return a.Image != b.Image ||
		a.NetworkMode != b.NetworkMode ||
		a.Host != b.Host ||
		a.HostPort != b.HostPort ||
		a.HostWebPort != b.HostWebPort ||
		a.Port != b.Port ||
		!slices.Equal(a.ExtraPorts, b.ExtraPorts) ||
		a.Volume != b.Volume ||
		a.VolumeTarget != b.VolumeTarget ||
		!slices.Equal(a.Cmd, b.Cmd) ||
		!slices.Equal(a.Env, b.Env)
}
