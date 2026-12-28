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
	svc.Port = s.Port // it listens there already
	spec := m.spec(svc)
	s.mu.Lock()
	imageChanged := spec.Image != s.spec.Image
	changed := imageChanged || containerSpecChanged(s.spec, spec)
	running := s.state == Running
	s.Service, s.spec = svc, spec
	s.mu.Unlock()
	if !changed {
		return nil
	}
	if imageChanged {
		m.mu.Lock()
		if !m.closed {
			m.wg.Go(func() { s.pull(spec.Image) })
		}
		m.mu.Unlock()
	}
	if !running {
		return nil
	}
	m.log.Info("stopping Service to apply updated container spec", "service", s.Name(), "image", spec.Image)
	return s.stopLocked(ctx, Stopped)
}

func containerSpecChanged(a, b container.Spec) bool {
	return a.Image != b.Image ||
		a.NetworkMode != b.NetworkMode ||
		!slices.Equal(a.Cmd, b.Cmd) ||
		!slices.Equal(a.Env, b.Env)
}
