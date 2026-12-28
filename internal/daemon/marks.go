package daemon

import (
	"context"

	"github.com/getbarn/barn/internal/api"
)

// PageLoaded records that a browser opened the Worktree served at domain
// (proxy.PageLoadRecorder). A page of one of its other HTTP Processes, such
// as Vite's, isn't the Worktree's app, so it doesn't count. The Dashboard
// shows the time, and which commits are newer than it.
func (r router) PageLoaded(domain string) {
	d := r.d
	if _, ok := d.serviceDomainLabel(domain); ok {
		return
	}
	s, process, ok := d.route(domain)
	if !ok || process != "" {
		return
	}
	at := d.cfg.Clock.Now()
	// It may be saved to disk, which the page shouldn't wait for.
	d.background(func() {
		if err := d.registry.RecordOpened(s.projectPath, s.name, at); err != nil {
			d.log.Error("recording that a Worktree was opened", "project", s.project, "dir", s.dir, "err", err)
		}
	})
}

// pinWorktree pins or unpins the Worktree req names.
func (d *Daemon) pinWorktree(ctx context.Context, req api.PinRequest) (api.PinResponse, error) {
	dir, err := d.worktreeDir(ctx, req.Dir, req.Worktree)
	if err != nil {
		return api.PinResponse{}, err
	}
	p, checkout, err := d.worktreeAt(ctx, dir)
	if err != nil {
		return api.PinResponse{}, err
	}
	if err := d.registry.SetPinned(p.Path, checkout.Name, req.Pinned, d.cfg.Clock.Now()); err != nil {
		return api.PinResponse{}, err
	}
	return api.PinResponse{Worktree: checkout.Dir, Pinned: req.Pinned}, nil
}
