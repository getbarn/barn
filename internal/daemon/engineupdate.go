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

func (d *Daemon) pluginAddHooks(ctx context.Context) plugin.AddHooks {
	return plugin.AddHooks{
		BeforeCommit: func(added plugin.Plugin, _ *plugin.Plugin) error {
			return d.updateServices(ctx, added)
		},
		CommitLock: func() func() {
			d.servicePluginMu.Lock()
			return d.servicePluginMu.Unlock
		},
		Rollback: func(old plugin.Plugin) {
			d.rollbackServices(ctx, old)
		},
	}
}

// reconcileUpdatedServices catches any Service registered concurrently with
// the old Engine manifest during BeforeCommit (before CommitLock swapped the
// Plugin) and brings it onto the newly committed Plugin p.
func (d *Daemon) reconcileUpdatedServices(ctx context.Context, p plugin.Plugin) {
	if err := d.updateServices(ctx, p); err != nil {
		d.log.Error("reconciling Services after Plugin update", "plugin", p.Name, "err", err)
	}
}
