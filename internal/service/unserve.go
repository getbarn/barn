package service

import (
	"context"
	"errors"
	"fmt"
)

// Unserve stops serving the Service called name, as when its Engine's Plugin
// is removed: it stops listening on its port, closes its connections and
// stops its container. It keeps the container's volume, and so the
// Service's data: serving it again later finds the data where it was.
//
// If it wasn't active and the container engine is unavailable, the error is
// ErrNotActive. If stopping an active container fails, ownership is retained
// in pendingStops so Manager.Close still stops the container cleanly at
// shutdown.
func (m *Manager) Unserve(ctx context.Context, name string) error {
	m.mu.Lock()
	s, ok := m.services[name]
	if ok {
		delete(m.services, name)
		m.pendingStops[s] = struct{}{}
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("no Service %s", name)
	}
	s.mu.Lock()
	s.unserved = true
	s.mu.Unlock()
	s.closeListeners()
	err := s.stop(ctx, Stopped)
	if err == nil || errors.Is(err, ErrNotActive) {
		m.mu.Lock()
		delete(m.pendingStops, s)
		m.mu.Unlock()
	}
	return err
}

// Volume is the name of the volume that keeps the data of the Service ref.
func (m *Manager) Volume(ref Ref) string {
	return m.opts.Prefix + "-" + ref.Engine + "-" + ref.Version
}
