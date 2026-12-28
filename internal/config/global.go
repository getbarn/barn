package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/getbarn/barn/internal/rootdomain"
)

// Global is the global config file (paths.Paths.GlobalConfig): defaults for
// every Project, which a Project's own config overrides.
type Global struct {
	// IdleTimeout is how long a Worktree may go without requests or open
	// connections before it is Idle, such as "30m".
	IdleTimeout *time.Duration `toml:"idle_timeout"`
	// ServiceIdleTimeout is how long a Service may go without connections
	// and without running Worktrees using it before it is stopped, such
	// as "1h".
	ServiceIdleTimeout *time.Duration `toml:"service_idle_timeout"`
	// ServiceProxy controls whether Barn proxies TCP connections to
	// host-network Services (default true, keeping ADR-0005 concurrent
	// lazy-start holding while eliminating Podman's rootlessport hop).
	// Setting service_proxy = false binds host-network Services directly on
	// their Service port once running, removing Barn's TCP proxy hop too.
	ServiceProxy *bool `toml:"service_proxy"`
	// BucketCopyLimit is the biggest a main Worktree's Bucket may be for a
	// new Worktree's Bucket to start as a copy of it, such as "1GB"; above
	// it the new Bucket starts empty. A Project's bucket_copy_limit
	// overrides it. See Layer.BucketCopyLimit.
	BucketCopyLimit *Size `toml:"bucket_copy_limit"`
	// Plugins are the machine-wide Plugins (added with `barn plugin add
	// --global`) turned on in every Project, by name.
	Plugins []string `toml:"plugins"`
	// RootDomain is the domain every name Barn serves is under
	// (ADR-0009), such as "barn.example.com"; rootdomain.Default if unset.
	// Only personal config sets it: a Project's config can't.
	RootDomain *string `toml:"root_domain"`
	// Listen are the addresses Barn listens on beside loopback, so
	// the developer's other devices reach it (ADR-0009): each an IP
	// address, or ListenTailscale for the machine's Tailscale IPv4
	// address. Never one meaning every interface.
	Listen []string `toml:"listen"`
	// Warnings are problems that don't stop the file loading, such as
	// unknown keys, each prefixed with the file's path.
	Warnings []string `toml:"-"`
}

const (
	globalRacyWindow   = 2 * time.Second
	globalMaxHashBytes = 64 << 10
	globalCacheLimit   = 256
)

type globalFileState struct {
	exists bool
	dir    bool
	reg    bool
	size   int64
	mod    time.Time
	ctim   time.Time
	dev    uint64
	ino    uint64
	racy   bool
	hash   [32]byte
}

type cachedGlobal struct {
	state  globalFileState
	global Global
	err    error
}

var globalCache = struct {
	sync.RWMutex
	byPath map[string]cachedGlobal
}{byPath: map[string]cachedGlobal{}}

func statGlobal(path string) (globalFileState, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return globalFileState{}, true
		}
		return globalFileState{}, false
	}
	var dev, ino uint64
	var ctim time.Time
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		dev = uint64(st.Dev)
		ino = uint64(st.Ino)
		ctim = time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	return globalFileState{
		exists: true,
		dir:    fi.IsDir(),
		reg:    fi.Mode().IsRegular(),
		size:   fi.Size(),
		mod:    fi.ModTime(),
		ctim:   ctim,
		dev:    dev,
		ino:    ino,
	}, true
}

func cloneGlobal(g Global) Global {
	if g.IdleTimeout != nil {
		v := *g.IdleTimeout
		g.IdleTimeout = &v
	}
	if g.ServiceIdleTimeout != nil {
		v := *g.ServiceIdleTimeout
		g.ServiceIdleTimeout = &v
	}
	if g.ServiceProxy != nil {
		v := *g.ServiceProxy
		g.ServiceProxy = &v
	}
	if g.BucketCopyLimit != nil {
		v := *g.BucketCopyLimit
		g.BucketCopyLimit = &v
	}
	if g.RootDomain != nil {
		v := *g.RootDomain
		g.RootDomain = &v
	}
	g.Plugins = slices.Clone(g.Plugins)
	g.Listen = slices.Clone(g.Listen)
	g.Warnings = slices.Clone(g.Warnings)
	return g
}

// LoadGlobal reads the global config file at path. A missing file (or an
// empty path) is an empty Global. Results are cached by file metadata so
// repeated lookups avoid re-reading and re-parsing unchanged config.
func LoadGlobal(path string) (Global, error) {
	var g Global
	if path == "" {
		return g, nil
	}
	nowState, statOK := statGlobal(path)
	if statOK {
		globalCache.RLock()
		cached, hit := globalCache.byPath[path]
		globalCache.RUnlock()
		if hit && cached.state.exists == nowState.exists && cached.state.dir == nowState.dir &&
			cached.state.reg == nowState.reg && cached.state.size == nowState.size &&
			cached.state.mod.Equal(nowState.mod) && cached.state.ctim.Equal(nowState.ctim) &&
			cached.state.dev == nowState.dev && cached.state.ino == nowState.ino {
			if !cached.state.racy {
				return cloneGlobal(cached.global), cached.err
			}
			if nowState.reg && nowState.size <= globalMaxHashBytes {
				if data, err := os.ReadFile(path); err == nil && sha256.Sum256(data) == cached.state.hash {
					return cloneGlobal(cached.global), cached.err
				}
			}
		}
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		globalCache.Lock()
		if len(globalCache.byPath) >= globalCacheLimit {
			clear(globalCache.byPath)
		}
		globalCache.byPath[path] = cachedGlobal{state: globalFileState{}}
		globalCache.Unlock()
		return g, nil
	}
	if err != nil {
		return g, err
	}
	if statOK && nowState.exists && nowState.reg && nowState.size <= globalMaxHashBytes && time.Since(nowState.mod) < globalRacyWindow {
		nowState.racy = true
		nowState.hash = sha256.Sum256(data)
	}
	g, err = parseGlobal(path, data)
	if err != nil {
		// Do not cache parse errors so fixes take effect immediately.
		return g, err
	}
	if statOK {
		globalCache.Lock()
		if len(globalCache.byPath) >= globalCacheLimit {
			clear(globalCache.byPath)
		}
		globalCache.byPath[path] = cachedGlobal{state: nowState, global: cloneGlobal(g)}
		globalCache.Unlock()
	}
	return g, nil
}

func parseGlobal(path string, data []byte) (Global, error) {
	var g Global
	md, err := toml.Decode(string(data), &g)
	if err != nil {
		return Global{}, decodeError(path, err)
	}
	if g.IdleTimeout != nil && *g.IdleTimeout <= 0 {
		return Global{}, fmt.Errorf("%s: idle_timeout must be positive, such as \"30m\", not %s", path, *g.IdleTimeout)
	}
	if g.ServiceIdleTimeout != nil && *g.ServiceIdleTimeout <= 0 {
		return Global{}, fmt.Errorf("%s: service_idle_timeout must be positive, such as \"1h\", not %s", path, *g.ServiceIdleTimeout)
	}
	if err := checkPluginNames(g.Plugins); err != nil {
		return Global{}, fmt.Errorf("%s: %w", path, err)
	}
	if g.RootDomain != nil {
		if err := rootdomain.Check(*g.RootDomain); err != nil {
			return Global{}, fmt.Errorf("%s: root_domain %w", path, err)
		}
	}
	for _, l := range g.Listen {
		if err := checkListen(l); err != nil {
			return Global{}, fmt.Errorf("%s: listen: %w", path, err)
		}
	}
	for _, key := range md.Undecoded() {
		g.Warnings = append(g.Warnings, fmt.Sprintf("%s: unknown key %q", path, key.String()))
	}
	return g, nil
}

// ListenTailscale is the listen keyword for the machine's Tailscale IPv4
// address.
const ListenTailscale = "tailscale"

// checkListen checks one of listen's addresses.
func checkListen(l string) error {
	if l == ListenTailscale {
		return nil
	}
	ip, err := netip.ParseAddr(l)
	if err != nil {
		return fmt.Errorf("%q is neither an IP address nor %q", l, ListenTailscale)
	}
	// Unmap: ::ffff:0.0.0.0 is 0.0.0.0 too.
	if ip.Unmap().IsUnspecified() {
		return fmt.Errorf("%q means every interface, and Barn never listens on every interface: "+
			"name the address your other devices reach this machine on, or %q", l, ListenTailscale)
	}
	return nil
}
