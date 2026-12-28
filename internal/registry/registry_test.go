package registry_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/registry"
	"github.com/getbarn/barn/internal/service"
)

func TestAServiceRecordedWithAPortAbove65535GetsAFreshPortWhileOthersKeepTheirs(t *testing.T) {
	// Barn once gave a version of an Engine with a high standard port,
	// such as rustfs's 9000, a port above 65535, which no Service can
	// listen on.
	path := filepath.Join(t.TempDir(), "registry.json")
	if err := os.WriteFile(path, []byte(`{"version": 1, "projects": [], "services": [
		{"engine": "rustfs", "version": "2", "port": 90002},
		{"engine": "redis", "version": "6", "port": 63706}
	]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rustfs := service.Ref{Engine: "rustfs", Version: "2"}
	redis := service.Ref{Engine: "redis", Version: "6"}

	// So the daemon doesn't serve it at its port when it starts.
	if got, want := r.Services(), []registry.Service{{Ref: redis, Port: 63706}}; !slices.Equal(got, want) {
		t.Fatalf("Services with a port %+v, want %+v", got, want)
	}
	if svc, err := r.PlanService(rustfs, []int{59002, 59003}); err != nil || svc.Port != 59002 {
		t.Fatalf("planned rustfs:2 at %d (%v), want 59002", svc.Port, err)
	}
	if svc, err := r.AddService(rustfs, []int{59002, 59003}); err != nil || svc.Port != 59002 {
		t.Fatalf("added rustfs:2 at %d (%v), want 59002", svc.Port, err)
	}
	// Every other recorded port never changes, even when it isn't among
	// the candidates any more.
	if svc, err := r.AddService(redis, []int{63800}); err != nil || svc.Port != 63706 {
		t.Fatalf("redis:6 got %d (%v), want its recorded 63706", svc.Port, err)
	}

	reopened, err := registry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []registry.Service{{Ref: redis, Port: 63706}, {Ref: rustfs, Port: 59002}}
	if got := reopened.Services(); !slices.Equal(got, want) {
		t.Fatalf("recorded Services %+v, want %+v", got, want)
	}
}

func TestAWorktreesMarksGoWithItAndStayWhenItMoves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, err := registry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	found := func(f ...registry.Found) { must(r.ApplyWorktrees(r.PlanWorktrees("/shop", f, nil))) }
	must(r.AddProject(registry.Project{Name: "shop", Path: "/shop"}))
	at := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	found(registry.Found{Name: "pay", Path: "/a/pay"}, registry.Found{Name: "tax", Path: "/a/tax"})
	must(r.RecordOpened("/shop", "pay", at))
	must(r.SetPinned("/shop", "pay", true, at))
	must(r.SetPinned("/shop", "tax", true, at))

	found(registry.Found{Name: "pay", Path: "/b/pay"}) // pay moved, tax is gone

	if got := r.Mark("/shop", "pay"); !got.Opened.Equal(at) || !got.Pinned.Equal(at) {
		t.Errorf("moved Worktree's marks %+v, want them kept", got)
	}
	// A new Worktree that takes a removed one's name starts afresh.
	found(registry.Found{Name: "pay", Path: "/b/pay"}, registry.Found{Name: "tax", Path: "/a/tax"})
	if got := r.Mark("/shop", "tax"); !got.Pinned.IsZero() {
		t.Errorf("a new Worktree got the old one's marks: %+v", got)
	}

	if _, err := r.RemoveProject("/shop"); err != nil {
		t.Fatal(err)
	}
	must(r.AddProject(registry.Project{Name: "shop", Path: "/shop"}))
	if got := r.Mark("/shop", "pay"); !got.Opened.IsZero() {
		t.Errorf("Unlinking kept marks: %+v", got)
	}
}

func TestOpeningAWorktreeAgainSoonIsSavedWithTheNextFlush(t *testing.T) {
	path := filepath.Join(t.TempDir(), "registry.json")
	r, err := registry.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.AddProject(registry.Project{Name: "shop", Path: "/shop"}); err != nil {
		t.Fatal(err)
	}
	saved := func() time.Time {
		t.Helper()
		again, err := registry.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return again.Mark("/shop", "").Opened
	}
	at := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	soon := at.Add(time.Second)
	for _, o := range []time.Time{at, soon} {
		if err := r.RecordOpened("/shop", "", o); err != nil {
			t.Fatal(err)
		}
	}

	if got := r.Mark("/shop", "").Opened; !got.Equal(soon) {
		t.Errorf("opened %s, want %s", got, soon)
	}
	if got := saved(); !got.Equal(at) {
		t.Errorf("saved %s, want only the first, %s: a page load a second later isn't worth a write", got, at)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := saved(); !got.Equal(soon) {
		t.Errorf("after Flush, saved %s, want %s", got, soon)
	}
}
