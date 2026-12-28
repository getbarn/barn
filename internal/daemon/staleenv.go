package daemon

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/dotenv"
	"github.com/getbarn/barn/internal/recipe"
	"github.com/getbarn/barn/internal/rootdomain"
)

const (
	envRacyWindow   = 2 * time.Second
	envMaxHashBytes = 64 << 10
	envCacheLimit   = 256
)

type envFileMeta struct {
	exists bool
	reg    bool
	size   int64
	mod    time.Time
	ctim   time.Time
	dev    uint64
	ino    uint64
	racy   bool
	hash   [32]byte
}

type cachedEnvFile struct {
	meta   envFileMeta
	parsed *dotenv.File
}

var staleEnvCache = struct {
	sync.RWMutex
	byPath map[string]cachedEnvFile
}{byPath: map[string]cachedEnvFile{}}

func readCachedEnvFile(path string) (*dotenv.File, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			staleEnvCache.Lock()
			if len(staleEnvCache.byPath) >= envCacheLimit {
				clear(staleEnvCache.byPath)
			}
			staleEnvCache.byPath[path] = cachedEnvFile{}
			staleEnvCache.Unlock()
		}
		return nil, false
	}
	if !fi.Mode().IsRegular() {
		return nil, false
	}
	var dev, ino uint64
	var ctim time.Time
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		dev = uint64(st.Dev)
		ino = uint64(st.Ino)
		ctim = time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec))
	}
	now := envFileMeta{
		exists: true,
		reg:    true,
		size:   fi.Size(),
		mod:    fi.ModTime(),
		ctim:   ctim,
		dev:    dev,
		ino:    ino,
	}
	staleEnvCache.RLock()
	cached, hit := staleEnvCache.byPath[path]
	staleEnvCache.RUnlock()
	if hit && cached.meta.exists && cached.meta.reg && cached.meta.size == now.size &&
		cached.meta.mod.Equal(now.mod) && cached.meta.ctim.Equal(now.ctim) &&
		cached.meta.dev == now.dev && cached.meta.ino == now.ino {
		if !cached.meta.racy {
			return cached.parsed, cached.parsed != nil
		}
		if now.size <= envMaxHashBytes {
			if data, err := os.ReadFile(path); err == nil && sha256.Sum256(data) == cached.meta.hash {
				return cached.parsed, cached.parsed != nil
			}
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	if now.size <= envMaxHashBytes && time.Since(now.mod) < envRacyWindow {
		now.racy = true
		now.hash = sha256.Sum256(data)
	}
	parsed := dotenv.Parse(data)
	staleEnvCache.Lock()
	if len(staleEnvCache.byPath) >= envCacheLimit {
		clear(staleEnvCache.byPath)
	}
	staleEnvCache.byPath[path] = cachedEnvFile{meta: now, parsed: parsed}
	staleEnvCache.Unlock()
	return parsed, true
}

// staleEnvKeys are the keys in the env files of the Worktree in dir (.env,
// then the test env file, such as .env.testing) that its Env Patch doesn't
// own and whose values name a host under a Root Domain Barn no longer
// serves: under localhost while the Root Domain is another, or under the
// previous Root Domain. Barn can't change them, so the developer is
// told which they are. cfg is the Worktree's config; main is whether it's
// the main Worktree. Only key names and files are returned, never values:
// env files hold secrets.
func (d *Daemon) staleEnvKeys(dir string, main bool, cfg recipe.Resolved) []api.StaleEnvKey {
	current := d.rootDomain()
	_, previous := d.registry.RootDomain()
	if rootdomain.IsDefault(current) && (previous == "" || previous == current) {
		return nil
	}
	owned := cfg.EnvFor(main)
	files := []string{envFileName}
	// The test env file is read even when Test Databases are off and the
	// Env Patch doesn't reach it: the tests still read it.
	if name := cmp.Or(cfg.TestEnv, recipe.DefaultTestEnv).File; name != envFileName {
		files = append(files, name)
	}
	var stale []api.StaleEnvKey
	for _, name := range files {
		f, ok := readCachedEnvFile(filepath.Join(dir, name))
		if !ok {
			continue
		}
		for _, key := range f.Keys() {
			if _, ok := owned[key]; ok {
				continue
			}
			if value, _ := f.Get(key); rootdomain.NamesStale(value, current, previous) {
				stale = append(stale, api.StaleEnvKey{Key: key, File: name})
			}
		}
	}
	return stale
}
