package daemon

import (
	"context"
	"fmt"

	"github.com/getbarn/barn/internal/plugin"
	"github.com/getbarn/barn/internal/service"
)

// updateServices serves the Services of the Engines of p, about to be
// installed over an earlier version of it, with p's Engine manifests from now
// on. A Service whose version p maps to a new image (ADR-0008) moves to it,
// with its data and port: see service.Manager.Update.
//
// If updating any Service fails, previously updated Services are rolled back
// to their prior Engine manifests and the error is returned so the caller does
// not commit an out-of-sync Plugin update.
func (d *Daemon) updateServices(ctx context.Context, p plugin.Plugin) error {
	var updated []service.Service
	for _, st := range d.services.List() {
		for _, e := range p.Engines {
			if e.Name != st.Engine.Name {
				continue
			}
			if err := d.services.Update(ctx, service.Service{Engine: e, Version: st.Version, Port: st.Port}); err != nil {
				for _, prev := range updated {
					if rerr := d.services.Update(ctx, prev); rerr != nil {
						d.log.Error("rolling back a Service's Engine update", "plugin", p.Name, "service", prev.Name(), "err", rerr)
					}
				}
				return fmt.Errorf("updating Service %s for Plugin %s: %w", st.Name(), p.Name, err)
			}
			updated = append(updated, st.Service)
		}
	}
	return nil
}

// rollbackServices best-effort restores Services to old's Engine manifests
// when a Plugin commit fails after updateServices already succeeded.
func (d *Daemon) rollbackServices(ctx context.Context, old plugin.Plugin) {
	if err := d.updateServices(ctx, old); err != nil {
		d.log.Error("rolling back Service updates after failed Plugin commit", "plugin", old.Name, "err", err)
	}
}
