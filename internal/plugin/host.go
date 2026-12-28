// Package plugin is Barn's Plugin host (ADR-0007): it reads Plugin
// manifests, keeps the installed Plugins, and runs their WASM modules with
// wazero as WASI commands, one JSON request on stdin and one JSON response
// on stdout, with the Project mounted read-only, a time limit, and stderr
// sent to Barn's logs.
//
// The daemon and the CLI each open a Host on the same directory of installed
// Plugins; the Recipe Resolver sees Plugins' Recipes only as recipe.Recipe
// values a Host hands it.
package plugin

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getbarn/barn/internal/catalog"
	"github.com/getbarn/barn/internal/config"
	"github.com/getbarn/barn/internal/detect"
	"github.com/getbarn/barn/internal/engine"
	"github.com/getbarn/barn/internal/recipe"
	"github.com/getbarn/barn/internal/runtimes"
)

// DefaultTimeout is how long one call to a Plugin's module may take.
const DefaultTimeout = 10 * time.Second

// CatalogSource is the Source of a Plugin fetched from the Catalog.
const CatalogSource = "Catalog"

// installedFile records, in an installed Plugin's directory, where it was
// added from and its module's hash.
const installedFile = "installed.json"

// Options configure a Host.
type Options struct {
	// Dir is where installed Plugins are kept, one directory each, named
	// after the Plugin.
	Dir string
	// CacheDir is where compiled modules are kept between runs of
	// Barn; "" keeps them in memory only.
	CacheDir string
	// Log receives what modules write to stderr, and Plugins skipped
	// because they can't be loaded. Nil discards it.
	Log *slog.Logger
	// Timeout is how long one call may take; DefaultTimeout if 0.
	Timeout time.Duration
	// GlobalConfig is the global config file, whose plugins turn on
	// machine-wide Plugins in every Project; "" for none.
	GlobalConfig string
	// Catalog, if set, returns the latest Catalog Barn has, or nil. An
	// Engine that a Catalog Plugin not installed adds is one Barn can
	// fetch, such as after an upgrade left the installed Plugins behind:
	// config naming it says to fetch it, rather than that the Engine is
	// unknown. It is called on every resolve, so it must not wait on the
	// network.
	Catalog func() *catalog.Catalog
}

// Plugin is a Plugin: its manifest, and where it came from.
type Plugin struct {
	Manifest
	// Dir is the Plugin's directory: where it is installed, or for one not
	// added yet, its source.
	Dir string
	// Source is where it was added from, such as the directory given to
	// `barn plugin add`.
	Source string
	// SHA256 is its module's hash, hex-encoded, as it was when added: the
	// installed Plugin is pinned to it. "" without a module.
	SHA256 string
	// Engines are the Engines it adds, read from its EngineFiles.
	Engines []*engine.Manifest
	// Global is true for a machine-wide Plugin, added with `barn plugin
	// add --global`: only personal config may turn it on (see global.go).
	Global bool
	// Digest, for a Plugin read from its source (Inspect), hashes
	// everything that decides what it is and may do: its manifest, Engine
	// files and module. Passing it to AddPreviewed installs the Plugin only
	// if its source still has what was previewed. "" once installed.
	Digest string
}

// installed is what installedFile records.
type installed struct {
	Source string `json:"source"`
	SHA256 string `json:"sha256,omitempty"`
	Global bool   `json:"global,omitempty"`
}

type serviceDomainEntry struct {
	engine *engine.Manifest
	domain engine.ServiceDomain
}

// hostSnapshot caches derived views of the installed Plugins so read-heavy
// hot paths (routing, SSE polling, ResolveDir, hook checks) do O(1) lookups
// without re-cloning and re-sorting h.plugins.
type hostSnapshot struct {
	gen            uint64
	sorted         []Plugin
	engines        engine.Set
	showing        []Plugin
	serviceDomains map[string]serviceDomainEntry
	hooked         map[string]bool
}

type resolvedEntry struct {
	hostGen uint64
	catalog *catalog.Catalog
	res     recipe.Resolved
	err     error
	deps    map[string]fileState
}

// Host keeps the installed Plugins and runs their modules. It is safe for
// concurrent use.
type Host struct {
	opts    Options
	runtime *runtime

	mu      sync.RWMutex
	plugins map[string]Plugin // by name
	snap    hostSnapshot

	cacheMu       sync.RWMutex
	resolvedCache map[string]resolvedEntry
}

func (h *Host) rebuildSnapshotLocked() {
	sorted := slices.SortedFunc(maps.Values(h.plugins), func(a, b Plugin) int { return cmp.Compare(a.Name, b.Name) })
	var engines engine.Set
	var showing []Plugin
	serviceDomains := map[string]serviceDomainEntry{}
	hooked := map[string]bool{}
	for _, p := range sorted {
		engines = append(engines, p.Engines...)
		d := p.Dashboard
		if len(d.Links)+len(d.Badges)+len(d.Actions) > 0 {
			showing = append(showing, p)
		}
		for _, e := range p.Engines {
			for _, sd := range e.Domains {
				serviceDomains[sd.Label] = serviceDomainEntry{engine: e, domain: sd}
			}
		}
		for _, ev := range p.Hooks {
			hooked[ev] = true
		}
	}
	h.snap = hostSnapshot{
		gen:            h.snap.gen + 1,
		sorted:         sorted,
		engines:        engines,
		showing:        showing,
		serviceDomains: serviceDomains,
		hooked:         hooked,
	}
	h.cacheMu.Lock()
	clear(h.resolvedCache)
	h.cacheMu.Unlock()
}

// Open loads the Plugins installed in opts.Dir. A Plugin that can't be
// loaded, such as one targeting another Plugin API version after Barn was
// updated, is skipped and logged.
func Open(opts Options) (*Host, error) {
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	opts.Timeout = cmp.Or(opts.Timeout, DefaultTimeout)
	rt, err := newRuntime(opts)
	if err != nil {
		return nil, err
	}
	h := &Host{opts: opts, runtime: rt, plugins: map[string]Plugin{}, resolvedCache: map[string]resolvedEntry{}}
	entries, err := os.ReadDir(opts.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		rt.close()
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		p, err := loadInstalled(filepath.Join(opts.Dir, e.Name()))
		if err != nil {
			opts.Log.Warn("skipping an installed Plugin that can't be loaded", "dir", e.Name(), "err", err)
			continue
		}
		h.plugins[p.Name] = p
	}
	h.rebuildSnapshotLocked()
	return h, nil
}

// Close releases the modules' runtime.
func (h *Host) Close() error {
	return h.runtime.close()
}

func loadInstalled(dir string) (Plugin, error) {
	m, err := LoadManifest(dir)
	if err != nil {
		return Plugin{}, err
	}
	data, err := os.ReadFile(filepath.Join(dir, installedFile))
	if err != nil {
		return Plugin{}, err
	}
	var in installed
	if err := json.Unmarshal(data, &in); err != nil {
		return Plugin{}, fmt.Errorf("%s: %w", filepath.Join(dir, installedFile), err)
	}
	engines, err := readEngines(os.DirFS(dir), dir, m)
	if err != nil {
		return Plugin{}, err
	}
	return Plugin{Manifest: m, Dir: dir, Source: in.Source, SHA256: in.SHA256, Engines: engines, Global: in.Global}, nil
}

// Inspect reads the Plugin in the directory src without adding it, and
// checks that it can be added: that its manifest is valid and its Recipes,
// Integrations and Engines don't take names Barn's or another installed
// Plugin's have.
func (h *Host) Inspect(src string) (Plugin, error) {
	p, err := readSource(src)
	if err != nil {
		return Plugin{}, err
	}
	m := p.Manifest
	if err := h.checkEngineNames(p); err != nil {
		return Plugin{}, err
	}
	taken := map[string]string{} // Recipe name → who has it
	h.mu.RLock()
	for _, other := range h.plugins {
		if other.Name == p.Name {
			continue // adding p replaces it
		}
		for _, r := range other.Recipes {
			taken[r.Name] = "Plugin " + other.Name
		}
	}
	h.mu.RUnlock()
	for _, r := range m.Recipes {
		if who, ok := taken[r.Name]; ok {
			return Plugin{}, fmt.Errorf("Plugin %s adds Recipe %s, but %s already has a Recipe of that name", p.Name, r.Name, who)
		}
	}
	if err := h.integrationsTaken(p); err != nil {
		return Plugin{}, err
	}
	return p, nil
}

// readSource reads the Plugin in the directory src, as its author has it:
// its manifest, Engines, and its module's hash.
func readSource(src string) (Plugin, error) {
	m, err := LoadManifest(src)
	if err != nil {
		return Plugin{}, err
	}
	engines, err := readEngines(os.DirFS(src), src, m)
	if err != nil {
		return Plugin{}, err
	}
	p := Plugin{Manifest: m, Dir: src, Source: src, Engines: engines}
	if m.needsModule() {
		if p.SHA256, err = fileSHA256(filepath.Join(src, filepath.FromSlash(m.module()))); err != nil {
			return Plugin{}, err
		}
	}
	digest := sha256.New()
	for _, f := range append([]string{ManifestFile}, m.EngineFiles...) {
		data, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(f)))
		if err != nil {
			return Plugin{}, err
		}
		fmt.Fprintf(digest, "%s %d\n", f, len(data))
		digest.Write(data)
	}
	fmt.Fprintf(digest, "module %s\n", p.SHA256)
	p.Digest = hex.EncodeToString(digest.Sum(nil))
	return p, nil
}

// ErrChanged is returned by AddPreviewed when the source no longer has the
// Plugin that was previewed.
var ErrChanged = errors.New("the Plugin's source changed since it was previewed")

// AddHooks are optional transactional hooks around installing a Plugin.
type AddHooks struct {
	// BeforeCommit runs outside Host's lock when replacing an existing Plugin,
	// before the new Plugin is written into place. Returning an error aborts
	// installation with the previous Plugin untouched.
	BeforeCommit func(added Plugin, replacing *Plugin) error
	// CommitLock, if set, is called immediately before acquiring Host's write
	// lock to swap the Plugin in memory and on disk, and its returned unlock
	// func runs right after Host's write lock is released.
	CommitLock func() (unlock func())
	// Rollback runs if the final disk/memory commit fails after BeforeCommit
	// succeeded. A BeforeCommit that fails undoes what it did itself.
	Rollback func(old Plugin)
}

// Add installs the Plugin in the directory src, copying its manifest and
// module so that later changes to src don't change what runs. A Plugin of the
// same name is replaced. It returns the Plugin added and the one it
// replaced, if any. See AddGlobal for a machine-wide Plugin.
func (h *Host) Add(src string) (added Plugin, replaced *Plugin, err error) {
	return h.add(src, src, false, "", AddHooks{})
}

// AddFrom is Add for a Plugin unpacked into src from somewhere else, such as
// the Catalog (CatalogSource), which it records as where it came from.
func (h *Host) AddFrom(src, source string) (added Plugin, replaced *Plugin, err error) {
	return h.add(src, source, false, "", AddHooks{})
}

// AddFromWithHook is AddFrom with transactional pre-commit, commit-lock, and
// rollback hooks.
func (h *Host) AddFromWithHook(src, source string, hooks AddHooks) (added Plugin, replaced *Plugin, err error) {
	return h.add(src, source, false, "", hooks)
}

// AddPreviewed is AddFrom (or AddGlobal, if global) for a Plugin the
// developer confirmed after Inspect showed it: it adds nothing, returning
// ErrChanged, unless src still has the Plugin whose Digest was digest.
func (h *Host) AddPreviewed(src, source string, global bool, digest string) (added Plugin, replaced *Plugin, err error) {
	if digest == "" {
		return Plugin{}, nil, errors.New("no previewed Plugin to add")
	}
	return h.add(src, source, global, digest, AddHooks{})
}

// AddPreviewedWithHook is AddPreviewed with transactional pre-commit,
// commit-lock, and rollback hooks.
func (h *Host) AddPreviewedWithHook(src, source string, global bool, digest string, hooks AddHooks) (added Plugin, replaced *Plugin, err error) {
	if digest == "" {
		return Plugin{}, nil, errors.New("no previewed Plugin to add")
	}
	return h.add(src, source, global, digest, hooks)
}

// add installs the Plugin in src, recording source as where it came from
// and whether it is machine-wide (see AddGlobal), if its Digest is digest
// (any, if "").
func (h *Host) add(src, source string, global bool, digest string, hooks AddHooks) (added Plugin, replaced *Plugin, err error) {
	p, err := h.Inspect(src)
	if err != nil {
		return Plugin{}, nil, err
	}
	if digest != "" && p.Digest != digest {
		return Plugin{}, nil, ErrChanged
	}
	inspected := p.Digest
	p.Source, p.Global, p.Digest = source, global, ""
	if err := os.MkdirAll(h.opts.Dir, 0o755); err != nil {
		return Plugin{}, nil, err
	}
	tmp, err := os.MkdirTemp(h.opts.Dir, ".add-"+p.Name+"-")
	if err != nil {
		return Plugin{}, nil, err
	}
	defer os.RemoveAll(tmp)
	files := append([]string{ManifestFile}, p.EngineFiles...)
	if p.needsModule() {
		files = append(files, p.module())
	}
	for _, f := range files {
		if err := copyFile(filepath.Join(src, filepath.FromSlash(f)), filepath.Join(tmp, filepath.FromSlash(f))); err != nil {
			return Plugin{}, nil, err
		}
	}
	record, err := json.Marshal(installed{Source: p.Source, SHA256: p.SHA256, Global: p.Global})
	if err != nil {
		return Plugin{}, nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, installedFile), record, 0o644); err != nil {
		return Plugin{}, nil, err
	}
	// The Plugin was hashed when inspected: check the copy is what was
	// hashed, so the pin is to what's installed.
	if copied, err := readSource(tmp); err != nil || copied.Digest != inspected {
		return Plugin{}, nil, fmt.Errorf("Plugin %s changed while it was being added; add it again", p.Name)
	}

	h.mu.RLock()
	existing, hasExisting := h.plugins[p.Name]
	h.mu.RUnlock()
	ranHook := false
	if hasExisting && hooks.BeforeCommit != nil {
		if err := hooks.BeforeCommit(p, &existing); err != nil {
			return Plugin{}, nil, err
		}
		ranHook = true
	}

	var unlockCommit func()
	if hooks.CommitLock != nil {
		unlockCommit = hooks.CommitLock()
	}
	h.mu.Lock()
	dir := filepath.Join(h.opts.Dir, p.Name)
	if err := os.RemoveAll(dir); err != nil {
		h.mu.Unlock()
		if unlockCommit != nil {
			unlockCommit()
		}
		if ranHook && hooks.Rollback != nil {
			hooks.Rollback(existing)
		}
		return Plugin{}, nil, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		h.mu.Unlock()
		if unlockCommit != nil {
			unlockCommit()
		}
		if ranHook && hooks.Rollback != nil {
			hooks.Rollback(existing)
		}
		return Plugin{}, nil, err
	}
	p.Dir = dir
	if old, ok := h.plugins[p.Name]; ok {
		replaced = &old
	}
	h.plugins[p.Name] = p
	h.runtime.forget(p.Name)
	h.rebuildSnapshotLocked()
	h.mu.Unlock()
	if unlockCommit != nil {
		unlockCommit()
	}
	return p, replaced, nil
}

// List returns the installed Plugins, sorted by name.
func (h *Host) List() []Plugin {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return slices.Clone(h.snap.sorted)
}

// Recipes are every Recipe that may detect a Project, in detection order:
// the installed Plugins', by Plugin name, then in the order each declares
// them.
func (h *Host) Recipes() []recipe.Recipe {
	return h.recipes(h.knownEngines(), nil)
}

// recipes are Recipes, whose layers' Services may name engines.
func (h *Host) recipes(engines engine.Known, reads map[string]fileState) []recipe.Recipe {
	var recipes []recipe.Recipe
	for _, p := range h.List() {
		for _, r := range p.Recipes {
			recipes = append(recipes, pluginRecipe{host: h, plugin: p, decl: r, engines: engines, reads: reads})
		}
	}
	return recipes
}

// ResolveDir resolves the Project in dir from its barn.toml and
// barn.local.toml with the installed Plugins' Recipes and Integrations
// (see Recipes and Integrations), checking the
// Runtimes found for dir if any are given. The daemon and the CLI read
// config only through it. The Plugins the config turns on (see turnedOn)
// are in Resolved.Plugins.
func (h *Host) ResolveDir(dir string, found ...runtimes.Runtime) (recipe.Resolved, error) {
	return h.resolveDir(dir, nil, found)
}

// ResolveDirAssuming is ResolveDir as if the Engines assumed were installed
// too, such as the Catalog's not fetched yet, to find which of them the
// Project's config names.
func (h *Host) ResolveDirAssuming(dir string, assumed []*engine.Manifest) (recipe.Resolved, error) {
	return h.resolveDir(dir, assumed, nil)
}

func (h *Host) currentCatalog() *catalog.Catalog {
	if h.opts.Catalog == nil {
		return nil
	}
	return h.opts.Catalog()
}

func (h *Host) resolveDir(dir string, assumed []*engine.Manifest, found []runtimes.Runtime) (recipe.Resolved, error) {
	if len(assumed) > 0 {
		return h.resolveDirUncached(dir, assumed, found, nil, nil)
	}
	h.mu.RLock()
	hostGen := h.snap.gen
	h.mu.RUnlock()
	cat := h.currentCatalog()

	h.cacheMu.RLock()
	cached, ok := h.resolvedCache[dir]
	h.cacheMu.RUnlock()
	if ok && cached.hostGen == hostGen && cached.catalog == cat && unchanged(cached.deps) {
		if cached.err != nil {
			return recipe.Resolved{}, cached.err
		}
		res := cloneResolved(cached.res)
		if found != nil {
			res.RuntimeWarnings = runtimes.Check(dir, found, res.Database.Engine)
		}
		return res, nil
	}

	deps := map[string]fileState{}
	record := func(path string) {
		if path == "" {
			return
		}
		if _, seen := deps[path]; !seen {
			deps[path] = stat(path)
		}
	}
	record(h.opts.GlobalConfig)
	record(filepath.Join(dir, config.FileName))
	record(filepath.Join(dir, config.LocalFileName))
	record(filepath.Join(dir, ".git"))

	res, err := h.resolveDirUncached(dir, nil, nil, cat, deps)
	if err != nil {
		// Don't cache errors so transient filesystem/permission fixes take
		// effect immediately on the next resolve.
		return recipe.Resolved{}, err
	}
	// Verify every observed dependency still matches before publishing to the
	// cache so a concurrent write mid-resolution isn't recorded as current.
	if unchanged(deps) {
		h.cacheMu.Lock()
		if len(h.resolvedCache) >= 256 {
			clear(h.resolvedCache)
		}
		h.resolvedCache[dir] = resolvedEntry{
			hostGen: hostGen,
			catalog: cat,
			res:     cloneResolved(res),
			deps:    deps,
		}
		h.cacheMu.Unlock()
	}
	if found != nil {
		res.RuntimeWarnings = runtimes.Check(dir, found, res.Database.Engine)
	}
	return res, nil
}

func (h *Host) resolveDirUncached(dir string, assumed []*engine.Manifest, found []runtimes.Runtime, cat *catalog.Catalog, deps map[string]fileState) (recipe.Resolved, error) {
	layers, err := config.LoadLayers(dir)
	if err != nil {
		return recipe.Resolved{}, err
	}
	on, err := h.turnedOn(layers)
	if err != nil {
		return recipe.Resolved{}, err
	}
	if cat == nil {
		cat = h.currentCatalog()
	}
	var scanner *detect.Scanner
	if deps != nil {
		scanner = detect.NewScanner(dir, func(path string) {
			if _, seen := deps[path]; !seen {
				deps[path] = stat(path)
			}
		})
	}
	installed := h.Engines()
	if len(assumed) > 0 {
		installed = append(slices.Clone(installed), assumed...)
	}
	engines := engine.Known{Installed: installed, Fetchable: h.fetchableEngines(cat)}
	res, err := recipe.Resolve(recipe.Input{
		Dir:              dir,
		Layers:           layers,
		Recipes:          h.recipes(engines, deps),
		Engines:          engines.Installed,
		FetchableEngines: engines.Fetchable,
		Integrations:     h.integrations(engines, deps),
		Runtimes:         found,
		Scanner:          scanner,
	})
	res.Plugins = on
	return res, err
}

func cloneResolved(r recipe.Resolved) recipe.Resolved {
	r.Integrations = slices.Clone(r.Integrations)
	r.IntegrationRules = maps.Clone(r.IntegrationRules)
	r.Plugins = slices.Clone(r.Plugins)
	r.Processes = slices.Clone(r.Processes)
	r.Disabled = slices.Clone(r.Disabled)
	if r.BucketCopyLimit != nil {
		v := *r.BucketCopyLimit
		r.BucketCopyLimit = &v
	}
	r.Env = maps.Clone(r.Env)
	r.LinkedEnv = maps.Clone(r.LinkedEnv)
	r.Services = slices.Clone(r.Services)
	r.Buckets = slices.Clone(r.Buckets)
	r.Copy = slices.Clone(r.Copy)
	r.OnCreate = slices.Clone(r.OnCreate)
	r.OnRemove = slices.Clone(r.OnRemove)
	r.TestDatabaseWarnings = slices.Clone(r.TestDatabaseWarnings)
	r.Warnings = slices.Clone(r.Warnings)
	r.RuntimeWarnings = slices.Clone(r.RuntimeWarnings)
	return r
}

// knownEngines are the installed Engines and those Barn can fetch.
func (h *Host) knownEngines() engine.Known {
	return engine.Known{Installed: h.Engines(), Fetchable: h.FetchableEngines()}
}

// FetchableEngines are the names of the Engines Barn hasn't installed but
// can fetch from the Catalog (see Options.Catalog): those that each Catalog
// Plugin not installed adds at its latest release for this Barn's Plugin
// API.
func (h *Host) FetchableEngines() []string {
	return h.fetchableEngines(h.currentCatalog())
}

func (h *Host) fetchableEngines(cat *catalog.Catalog) []string {
	if cat == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var engines []string
	for _, p := range cat.Plugins {
		if _, installed := h.plugins[p.Name]; installed {
			continue
		}
		if releases := cat.ReleasesInRange(p.Name, MinAPIVersion, APIVersion); len(releases) > 0 {
			engines = append(engines, releases[0].Engines...)
		}
	}
	return engines
}

// call runs p's module for req about the Project in dir, decoding its
// response into res. what names the call in errors, such as "the procfile
// Recipe (Plugin procfile)".
func (h *Host) call(p Plugin, what string, req request, dir string, res any) error {
	return h.callTracked(p, what, req, dir, res, nil)
}

func (h *Host) callTracked(p Plugin, what string, req request, dir string, res any, reads map[string]fileState) error {
	out, depReads, err := h.runtime.callTracked(p, req, dir)
	if reads != nil {
		// Preserve earlier observations so a later read during the same
		// resolution cannot overwrite an older state and hide a mid-resolve edit.
		for k, v := range depReads {
			if _, exists := reads[k]; !exists {
				reads[k] = v
			}
		}
	}
	return decode(what, out, err, res)
}

// callFresh is call without reusing an earlier call's result (see
// runtime.callFresh).
func (h *Host) callFresh(p Plugin, what string, req request, dir string, res any) error {
	out, err := h.runtime.callFresh(p, req, dir)
	return decode(what, out, err, res)
}

type errorEnvelope interface {
	responseErr() string
}

// decode reads a module's response out (or the error err running it) into
// res. what names the call, as for Host.call.
func decode(what string, out []byte, err error, res any) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if ee, ok := res.(errorEnvelope); ok {
		if uerr := json.Unmarshal(out, res); uerr == nil {
			if msg := ee.responseErr(); msg != "" {
				return fmt.Errorf("%s: %s", what, msg)
			}
			return nil
		}
	}
	var envelope struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		return fmt.Errorf("%s answered with something other than a JSON response: %w", what, err)
	}
	if envelope.Error != "" {
		return fmt.Errorf("%s: %s", what, envelope.Error)
	}
	if err := json.Unmarshal(out, res); err != nil {
		return fmt.Errorf("%s answered with a response Barn can't read: %w", what, err)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func fileSHA256(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
