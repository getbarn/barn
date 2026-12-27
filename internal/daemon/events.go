package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/gitrepo"
	"github.com/getbarn/barn/internal/plugin"
	"github.com/getbarn/barn/internal/recipe"
)

// eventsInterval is how often GET /v1/events looks for changes. It is
// polling, so it uses real time, not the clock.
const eventsInterval = 500 * time.Millisecond

var eventFeedNames = [4]string{"projects", "services", "orphans", "daemon"}

type eventSub struct {
	notify chan struct{}
}

// eventHub runs at most one polling loop while one or more SSE clients are
// connected to GET /v1/events, marshalling each feed once per tick and
// fanning out changed payloads to all subscribers.
type eventHub struct {
	mu      sync.Mutex
	subs    map[*eventSub]struct{}
	running bool
	stop    chan struct{}
	feeds   [4][]byte
	wg      sync.WaitGroup
}

func (h *eventHub) wait() {
	h.wg.Wait()
}

// projectList is every Project with its Worktrees' states: the body of
// GET /v1/projects and of each `projects` event.
func (d *Daemon) projectList() api.ProjectList {
	list := api.ProjectList{Projects: []api.Project{}}
	for _, p := range d.registry.Projects() {
		ap := d.apiProject(p)
		ap.Warnings = d.unfetchedWarnings(p.Path)
		ap.DefaultBranch = d.defaultBranch(p.Path)
		for i, w := range ap.Worktrees {
			w = d.withState(w)
			if !w.Main {
				w.Merge = d.mergeStatus(p.Path, ap.DefaultBranch, w.Path)
				w.Created = gitrepo.Created(w.Path)
			}
			if cfg, err := d.plugins.ResolveDir(w.Path); err == nil {
				w.Declared = declaredProcesses(cfg)
				w.PluginItems = d.worktreeItems(plugin.ScopeWorktree, ap.Name, w, cfg)
				w.StaleEnvKeys = d.staleEnvKeys(w.Path, w.Main, cfg)
				if w.Main {
					ap.PluginItems = d.worktreeItems(plugin.ScopeProject, ap.Name, w, cfg)
				}
			}
			ap.Worktrees[i] = w
		}
		list.Projects = append(list.Projects, ap)
	}
	d.forgetMerges(list.Projects)
	return list
}

// declaredProcesses are the Processes a Worktree whose resolved config is
// cfg declares.
func declaredProcesses(cfg recipe.Resolved) []api.DeclaredProcess {
	var procs []api.DeclaredProcess
	for _, p := range cfg.Processes {
		procs = append(procs, api.DeclaredProcess{
			Name: p.Name, StartMode: p.StartMode.String(), Primary: p.Primary, HTTP: p.HTTP,
		})
	}
	return procs
}

func (d *Daemon) subscribeEvents() *eventSub {
	sub := &eventSub{notify: make(chan struct{}, 1)}
	h := &d.events
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[*eventSub]struct{}{}
	}
	h.subs[sub] = struct{}{}
	if !h.running {
		h.running = true
		h.feeds = [4][]byte{}
		stop := make(chan struct{})
		h.stop = stop
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			d.runEventHub(stop)
		}()
	} else {
		// Current snapshot is already available: wake this subscriber at once.
		select {
		case sub.notify <- struct{}{}:
		default:
		}
	}
	h.mu.Unlock()
	return sub
}

func (d *Daemon) unsubscribeEvents(sub *eventSub) {
	h := &d.events
	h.mu.Lock()
	delete(h.subs, sub)
	if len(h.subs) == 0 && h.running {
		close(h.stop)
		h.stop = nil
		h.running = false
		h.feeds = [4][]byte{}
	}
	h.mu.Unlock()
}

func (d *Daemon) runEventHub(stop <-chan struct{}) {
	readers := [4]func() any{
		func() any { return d.projectList() },
		func() any { return d.listServices() },
		func() any { return d.listOrphans() },
		func() any { return d.daemonInfo() },
	}
	tick := time.NewTicker(eventsInterval)
	defer tick.Stop()
	var prev [4][]byte
	for {
		changed := false
		var next [4][]byte
		for i, read := range readers {
			b, err := json.Marshal(read())
			if err != nil {
				d.log.Error("encoding event", "event", eventFeedNames[i], "err", err)
				next[i] = prev[i]
				continue
			}
			next[i] = b
			if !bytes.Equal(b, prev[i]) {
				changed = true
			}
		}
		if changed {
			prev = next
			h := &d.events
			h.mu.Lock()
			// Only publish if this hub instance is still the active one.
			if h.stop == stop {
				h.feeds = next
				for sub := range h.subs {
					select {
					case sub.notify <- struct{}{}:
					default:
					}
				}
			}
			h.mu.Unlock()
		}
		select {
		case <-tick.C:
		case <-stop:
			return
		case <-d.closing:
			return
		}
	}
}

// handleEvents is GET /v1/events, a stream of server-sent events: a
// `projects` event (data = the api.ProjectList GET /v1/projects returns),
// a `services` event (data = the api.ServiceList of GET /v1/services), an
// `orphans` event (data = the api.OrphanList of GET /v1/orphans) and a
// `daemon` event (data = the api.DaemonInfo of GET /v1/daemon, with the
// Root Domain and listen addresses) at once, then another of each whenever
// it changes. It ends when the client goes away or the daemon shuts down.
//
// Changes are found by comparing each list every eventsInterval in one
// shared hub across all connected clients, so anything those routes report
// shows up here without its code having to announce it and multiple open
// Dashboard tabs do not multiply daemon work.
func (d *Daemon) handleEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)

	sub := d.subscribeEvents()
	defer d.unsubscribeEvents(sub)

	var last [4][]byte
	for {
		d.events.mu.Lock()
		snap := d.events.feeds
		d.events.mu.Unlock()

		sent := false
		for i, b := range snap {
			if b == nil || bytes.Equal(b, last[i]) {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventFeedNames[i], b); err != nil {
				return
			}
			last[i] = b
			sent = true
		}
		if sent {
			if err := rc.Flush(); err != nil {
				return
			}
		}
		select {
		case <-sub.notify:
		case <-r.Context().Done():
			return
		case <-d.closing:
			return
		}
	}
}
