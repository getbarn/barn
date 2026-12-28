package gitrepo

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MainDir is the main Worktree's directory of the linked Worktree whose root
// is dir, read from git's files without running git: dir/.git is a file
// naming the Worktree's git dir, whose commondir names the repository's .git.
// false if dir isn't the root of a linked Worktree (the main Worktree's .git
// is a directory).
func MainDir(dir string) (string, bool) {
	gitDir, ok := linkedGitDir(dir)
	if !ok {
		return "", false
	}
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return "", false
	}
	commonDir := relativeTo(gitDir, strings.TrimSpace(string(common)))
	if filepath.Base(commonDir) != ".git" {
		return "", false // a bare repository has no main Worktree
	}
	return filepath.Dir(commonDir), true
}

// resolveFast resolves a checkout when dir is the checkout root itself,
// avoiding spawning `git rev-parse` for the common Daemon/Dashboard/CLI case.
// Subdirectories, submodules, bare repositories, repositories owned by
// another user (which git checks against safe.directory), and error cases
// return false so Resolve falls back to git.
func resolveFast(dir string) (Checkout, bool) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Checkout{}, false
	}
	eval, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return Checkout{}, false
	}
	eval = filepath.Clean(eval)
	rootFI, err := os.Stat(eval)
	if err != nil || !rootFI.IsDir() || !ownedByCurrentUser(rootFI) {
		return Checkout{}, false
	}
	dotGit := filepath.Join(eval, ".git")
	fi, err := os.Lstat(dotGit)
	if err != nil {
		return Checkout{}, false
	}
	if !ownedByCurrentUser(fi) {
		return Checkout{}, false
	}
	if fi.IsDir() {
		if !validGitCommonDir(dotGit) {
			return Checkout{}, false
		}
		if hfi, err := os.Stat(filepath.Join(dotGit, "HEAD")); err != nil || !hfi.Mode().IsRegular() {
			return Checkout{}, false
		}
		return Checkout{MainDir: eval, Dir: eval}, true
	}
	if !fi.Mode().IsRegular() {
		return Checkout{}, false
	}
	gitDir, ok := linkedGitDir(eval)
	if !ok {
		return Checkout{}, false
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return Checkout{}, false
	}
	gitDir = filepath.Clean(gitDir)
	if gfi, err := os.Stat(gitDir); err != nil || !gfi.IsDir() || !ownedByCurrentUser(gfi) {
		return Checkout{}, false
	}
	if hfi, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil || !hfi.Mode().IsRegular() {
		return Checkout{}, false
	}
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return Checkout{}, false
	}
	commonDir := relativeTo(gitDir, strings.TrimSpace(string(common)))
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil {
		return Checkout{}, false
	}
	commonDir = filepath.Clean(commonDir)
	if filepath.Base(commonDir) != ".git" {
		return Checkout{}, false
	}
	if cfi, err := os.Stat(commonDir); err != nil || !cfi.IsDir() || !ownedByCurrentUser(cfi) || !validGitCommonDir(commonDir) {
		return Checkout{}, false
	}
	if filepath.Dir(gitDir) != filepath.Join(commonDir, "worktrees") {
		return Checkout{}, false
	}
	return Checkout{MainDir: filepath.Dir(commonDir), Dir: eval, Name: filepath.Base(gitDir)}, true
}

func ownedByCurrentUser(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Geteuid())
}

func validGitCommonDir(dir string) bool {
	ofi, err := os.Stat(filepath.Join(dir, "objects"))
	if err != nil || !ofi.IsDir() {
		return false
	}
	rfi, err := os.Stat(filepath.Join(dir, "refs"))
	return err == nil && rfi.IsDir()
}

// relativeTo is path, made absolute against dir if it is relative.
func relativeTo(dir, path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}
