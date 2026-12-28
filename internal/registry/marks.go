package registry

import (
	"slices"
	"time"
)

// Mark is what Barn remembers about a Worktree for the Dashboard's Home
// page. It belongs to the Worktree's name, so it stays when the Worktree
// moves to another path, and goes when the Worktree or its Project does.
type Mark struct {
	// Project is the owning Project's Path.
	Project string `json:"project"`
	// Worktree is git's name for the Worktree; "" for the main Worktree.
	Worktree string `json:"worktree"`
	// Opened is when a browser last loaded a page of it; zero if none has.
	Opened time.Time `json:"opened,omitzero"`
	// Pinned is when it was pinned; zero if it isn't.
	Pinned time.Time `json:"pinned,omitzero"`
}

// openedSaveInterval is how much newer than the saved one a Worktree's
// Opened must be to be written to disk by itself. Someone clicking through
// an app loads a page every few seconds, and each write is synced to disk.
const openedSaveInterval = time.Minute

// Mark returns what is remembered about the Project's Worktree called
// worktree ("" for the main Worktree).
func (r *Registry) Mark(project, worktree string) Mark {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.markLocked(project, worktree)
}

func (r *Registry) markLocked(project, worktree string) Mark {
	for _, m := range r.state.Marks {
		if m.Project == project && m.Worktree == worktree {
			return m
		}
	}
	return Mark{Project: project, Worktree: worktree}
}

// RecordOpened records that a browser loaded a page of the Worktree at at.
// Unlike every other change, it may only be kept in memory: it is on disk
// once a minute has passed since the last one that was, with the next change
// of anything else, or after Flush.
func (r *Registry) RecordOpened(project, worktree string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.markLocked(project, worktree)
	if !at.After(m.Opened) || !r.hasWorktreeLocked(project, worktree) {
		return nil
	}
	m.Opened = at
	r.state = r.state.withMark(m)
	r.unsaved = true
	key := projectWorktreeKey{project, worktree}
	if at.Sub(r.openedSaved[key]) < openedSaveInterval {
		return nil
	}
	if err := r.save(r.state); err != nil {
		return err
	}
	if r.openedSaved == nil {
		r.openedSaved = map[projectWorktreeKey]time.Time{}
	}
	r.openedSaved[key] = at
	return nil
}

// SetPinned pins the Worktree at at, or unpins it, and persists the change.
// Pinning a pinned Worktree leaves when it was pinned as it was.
func (r *Registry) SetPinned(project, worktree string, pinned bool, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.markLocked(project, worktree)
	if pinned == !m.Pinned.IsZero() {
		return nil
	}
	m.Pinned = time.Time{}
	if pinned {
		m.Pinned = at
	}
	next := r.state.withMark(m)
	if err := r.save(next); err != nil {
		return err
	}
	r.state = next
	return nil
}

// Flush writes what RecordOpened only kept in memory.
func (r *Registry) Flush() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.unsaved {
		return nil
	}
	return r.save(r.state)
}

// hasWorktreeLocked reports whether the Project has a Worktree called
// worktree, so a page that finishes loading as its Worktree is removed
// doesn't leave a Mark behind.
func (r *Registry) hasWorktreeLocked(project, worktree string) bool {
	if _, ok := r.idx.projectsByPath[project]; !ok {
		return false
	}
	_, ok := r.idx.worktreeLabels[projectWorktreeKey{project, worktree}]
	return ok || worktree == ""
}

// withMark is s with m in place of the Mark its Worktree had.
func (s state) withMark(m Mark) state {
	s.Marks = slices.DeleteFunc(slices.Clone(s.Marks), func(o Mark) bool {
		return o.Project == m.Project && o.Worktree == m.Worktree
	})
	if !m.Opened.IsZero() || !m.Pinned.IsZero() {
		s.Marks = append(s.Marks, m)
	}
	return s
}
