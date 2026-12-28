package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/plugin"
	"github.com/getbarn/barn/internal/service"
)

// Replacing an installed Plugin moves its Engines' Services to the new
// manifests first, and commits the Plugin only if every one of them moved. It
// is one transaction: replacePlugin runs one at a time, a Service registered
// meanwhile is served with the manifest about to be installed (see
// lookupEngine), and a failure puts every Service back on the old manifests.

// rollbackTimeout bounds putting Services back after a failed Plugin update.
const rollbackTimeout = time.Minute

// replacePlugin installs a Plugin with add, one of plugin.Host's Add
// methods, given the hooks that keep the Services of its Engines, if it
// replaces an installed Plugin, in step with it.
func (d *Daemon) replacePlugin(ctx context.Context, add func(plugin.AddHooks) (plugin.Plugin, *plugin.Plugin, error)) (plugin.Plugin, *plugin.Plugin, error) {
	d.pluginChangeMu.Lock()
	defer d.pluginChangeMu.Unlock()
	return add(d.pluginAddHooks(ctx))
}

func (d *Daemon) pluginAddHooks(ctx context.Context) plugin.AddHooks {
	return plugin.AddHooks{
		BeforeCommit: func(added plugin.Plugin, old *plugin.Plugin) error {
			// Before listing the Services to update: one registered earlier is
			// in the list, and one registered later has the new manifest.
			d.setIncomingEngines(added.Engines)
			if err := d.updateServices(ctx, added); err != nil {
				d.setIncomingEngines(nil)
				d.rollbackServices(ctx, *old)
				return err
			}
			return nil
		},
		CommitLock: func() func() {
			d.servicePluginMu.Lock()
			return func() {
				d.incomingEngines = nil
				d.servicePluginMu.Unlock()
			}
		},
		Rollback: func(old plugin.Plugin) {
			d.rollbackServices(ctx, old)
		},
	}
}

func (d *Daemon) setIncomingEngines(engines []*engine.Manifest) {
	d.servicePluginMu.Lock()
	defer d.servicePluginMu.Unlock()
	d.incomingEngines = engines
}

// lookupEngine is the manifest to serve the Services of the Engine name with:
// the one a Plugin update under way is about to install, or the installed one.
// The caller holds servicePluginMu until it has served the Service.
func (d *Daemon) lookupEngine(name string) (*engine.Manifest, bool) {
	installed, ok := d.plugins.Engines().Lookup(name)
	if !ok {
		return nil, false
	}
	for _, e := range d.incomingEngines {
		if e.Name == name {
			return e, true
		}
	}
	return installed, true
}

// updateServices serves the Services of the Engines of p, about to be
// installed over an earlier version of it, with p's Engine manifests from now
// on. A Service whose version p maps to a new image (ADR-0008) moves to it,
// with its data and port: see service.Manager.Update. It stops at the first
// Service that can't be updated; the caller puts the others back with
// rollbackServices.
func (d *Daemon) updateServices(ctx context.Context, p plugin.Plugin) error {
	return d.eachServiceOf(p, func(svc service.Service) error {
		if err := d.services.Update(ctx, svc); err != nil {
			return fmt.Errorf("updating Service %s for Plugin %s: %w", svc.Name(), p.Name, err)
		}
		return nil
	})
}

// rollbackServices puts every Service of old's Engines back on old's
// manifests, as far as it can, when an update of old failed. It does even if
// the update failed because ctx ended.
func (d *Daemon) rollbackServices(ctx context.Context, old plugin.Plugin) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	d.eachServiceOf(old, func(svc service.Service) error {
		if err := d.services.Update(ctx, svc); err != nil {
			d.log.Error("rolling back a Service's Engine update", "plugin", old.Name, "service", svc.Name(), "err", err)
		}
		return nil
	})
}

// eachServiceOf calls f with each served Service of p's Engines, with p's
// manifest, until f fails.
func (d *Daemon) eachServiceOf(p plugin.Plugin, f func(service.Service) error) error {
	for _, st := range d.services.List() {
		for _, e := range p.Engines {
			if e.Name != st.Engine.Name {
				continue
			}
			if err := f(service.Service{Engine: e, Version: st.Version, Port: st.Port}); err != nil {
				return err
			}
		}
	}
	return nil
}
