package dashboard_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/dashboard"
)

// The rules in DESIGN.md that only a browser can check, with the Dashboard's
// real files and headers in front of a pretend daemon.

func TestTheSidePanelMovesNothingBehindIt(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/")
	const boxes = `JSON.stringify([...document.querySelectorAll("#page *")].map((el) => {
		const r = el.getBoundingClientRect(); return [r.x, r.y, r.width, r.height]; }))`

	before := b.eval(boxes)
	b.run(chromedp.Click(chromedp.CSS(peek("checkout"))))
	b.until("the panel to open", panelIsOpen)

	if after := b.eval(boxes); after != before {
		t.Errorf("opening the panel moved the page behind it:\nbefore %s\nafter  %s", before, after)
	}
	b.run(chromedp.Focus(chromedp.CSS(".resize")), chromedp.KeyEvent(kb.Home)) // the narrowest
	b.until("the panel to be 400px wide", `document.querySelector("#panel").offsetWidth === 400`)
	if after := b.eval(boxes); after != before {
		t.Error("resizing the panel moved the page behind it")
	}
}

func TestAClickOutsideTheSidePanelOnlyClosesIt(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/")
	// Count the clicks that reach a link, so the test needs no new tab.
	b.eval(`window.followed = 0; document.addEventListener("click", (e) => {
		if (e.target.closest("#page a")) { window.followed++; e.preventDefault(); } }, true); ""`)
	const link = `document.querySelector(".tile-name").getBoundingClientRect()`
	x, y := evaluate[float64](b, link+`.x + 10`), evaluate[float64](b, link+`.y + 10`)

	b.run(chromedp.Click(chromedp.CSS(peek("checkout"))))
	b.until("the panel to open", panelIsOpen)
	b.run(chromedp.MouseClickXY(x, y))
	b.until("the panel to close", `!`+panelIsOpen+` && location.pathname === "/"`)

	if got := b.eval(`String(window.followed)`); got != "0" {
		t.Error("the click that closed the panel also followed the link under it")
	}
	b.until("the dim to go", `getComputedStyle(document.querySelector("#dim")).visibility === "hidden"`)
	b.run(chromedp.MouseClickXY(x, y))
	b.until("the link to work again", `window.followed === 1`)
}

func TestALiveUpdateKeepsAnOpenDialog(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/projects/shop?worktree=checkout&tab=details")
	b.run(chromedp.Click(chromedp.CSS(`[data-act="remove"]`)))
	b.until("the Remove dialog", `document.querySelector("dialog[open] .danger") !== null`)

	b.daemon.setState("checkout", "stopped")
	b.until("the update to be drawn", `document.querySelector("#panel .status").textContent === "Stopped"`)

	if got := b.eval(`String(document.querySelectorAll("dialog[open]").length)`); got != "1" {
		t.Fatalf("%s dialogs open after a live update, want the 1 that was", got)
	}
	b.run(chromedp.Click(chromedp.CSS(`dialog .danger`)))
	b.until("the panel of the removed Worktree to close", `!`+panelIsOpen+` && !document.querySelector("dialog")`)
	if got := b.eval(`document.activeElement.id`); got != "search" {
		t.Errorf("the focus is on %q after a removal, want the search", got)
	}
}

func TestASidePanelHasItsOwnURL(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/")
	b.run(chromedp.Click(chromedp.CSS(peek("checkout"))))
	b.until("the panel to open", panelIsOpen)

	b.run(chromedp.Reload())
	b.until("the panel again after a reload", panelIsOpen+` && document.title === "checkout · Barn"`)
	b.run(chromedp.NavigateBack())
	b.until("Back to close the panel", `!`+panelIsOpen)
}

func TestSearchingOpensAWorktreeFromTheKeyboard(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/")
	b.until("the search to have the focus", `document.activeElement.id === "search"`)
	b.run(chromedp.KeyEvent("shop chec"))
	b.until("only checkout", `document.querySelectorAll(".tile").length === 1`)
	b.daemon.setState("checkout", "idle")
	b.until("the update to be drawn", `document.querySelector(".tile .status").textContent === "Idle"`)
	if got := b.eval(`document.activeElement.value`); got != "shop chec" {
		t.Errorf("a live update left %q in the search, want what was typed", got)
	}
}

func TestAProjectIsMarkedByItsInitials(t *testing.T) {
	t.Parallel()
	b := openDashboard(t, "/")
	b.run(chromedp.Evaluate[chromedp.Void](`import("/text.js").then((m) => { window.initials = m.initials; }); undefined`))
	b.until("text.js", `Boolean(window.initials)`)
	for name, want := range map[string]string{
		"atlas": "A", "docs-site": "DS", "my_cool.app": "MC", ".dotfiles": "D", "élan": "É",
	} {
		if got := b.eval(fmt.Sprintf(`initials(%q)`, name)); got != want {
			t.Errorf("the initials of %q are %q, want %q", name, got, want)
		}
	}
	if got := b.eval(`document.querySelector(".tile .project-icon").textContent`); got != "S" {
		t.Errorf("shop is marked %q, want S", got)
	}
}

const panelIsOpen = `document.querySelector("#panel").hasAttribute("data-open")`

// peek is the Changes button on a Worktree's tile.
func peek(worktree string) string {
	return fmt.Sprintf(`.tile [data-id="/src/shop-%s"][data-tab="changes"]`, worktree)
}

// browser is a tab showing the Dashboard.
type browser struct {
	t      *testing.T
	ctx    context.Context
	daemon *fakeDaemon
}

// openDashboard opens path in a new browser and waits for the Worktrees. The
// test fails if the page logs an error, such as a script or style that the
// Content-Security-Policy blocked.
func openDashboard(t *testing.T, path string) *browser {
	t.Helper()
	d := &fakeDaemon{changed: make(chan struct{})}
	d.projects = []api.Project{{Name: "shop", Path: "/src/shop", DefaultBranch: "main", Worktrees: []api.Worktree{
		worktree(""), worktree("checkout"), worktree("wishlist"),
	}}}
	srv := httptest.NewTLSServer(dashboard.Handler(func() string { return "127.0.0.1" }, d.routes(), http.NotFoundHandler()))

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chrome(t)), chromedp.NoSandbox, chromedp.WindowSize(1440, 900),
		chromedp.Flag("ignore-certificate-errors", true))
	ctx, stopBrowser := chromedp.NewExecAllocator(t.Context(), opts...)
	ctx, stopTab := chromedp.NewContext(ctx, chromedp.WithListener(func(ev any) {
		switch ev := ev.(type) {
		case *runtime.EventExceptionThrown:
			t.Errorf("the page threw: %v", ev.ExceptionDetails)
		case *log.EventEntryAdded:
			if ev.Entry.Level == log.EntryLevelError {
				t.Errorf("the page logged an error: %s %s", ev.Entry.Text, ev.Entry.URL)
			}
		}
	}))
	ctx, stopWaiting := context.WithTimeout(ctx, time.Minute)
	t.Cleanup(func() {
		stopWaiting()
		stopTab()
		stopBrowser()
		srv.CloseClientConnections() // the events never end by themselves
		srv.Close()
	})
	b := &browser{t: t, ctx: ctx, daemon: d}
	b.run(chromedp.Navigate(srv.URL+path), chromedp.WaitReady(chromedp.CSS(".tile")))
	b.until("the fonts", `document.fonts.status === "loaded"`)
	return b
}

// chrome is the browser to test with: $BARN_TEST_CHROME, or a Chrome on the
// PATH. Without one the test is skipped, except in CI, which has one.
func chrome(t *testing.T) string {
	t.Helper()
	for _, name := range []string{os.Getenv("BARN_TEST_CHROME"), "google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatal("no Chrome on the PATH")
	}
	t.Skip("no Chrome on the PATH: set BARN_TEST_CHROME to one to run this test")
	return ""
}

func (b *browser) run(actions ...chromedp.Action[chromedp.Void]) {
	b.t.Helper()
	if err := chromedp.Do(b.ctx, actions...); err != nil {
		b.t.Fatal(err)
	}
}

// eval returns the string the JavaScript expression js gives.
func (b *browser) eval(js string) string {
	b.t.Helper()
	return evaluate[string](b, js)
}

func evaluate[T any](b *browser, js string) T {
	b.t.Helper()
	got, err := chromedp.Run(b.ctx, chromedp.Evaluate[T](js))
	if err != nil {
		b.t.Fatalf("%s: %v", js, err)
	}
	return got
}

// until waits for the JavaScript condition to hold.
func (b *browser) until(what, condition string) {
	b.t.Helper()
	if _, err := chromedp.Run(b.ctx, chromedp.Poll[bool](condition, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		b.t.Fatalf("waiting for %s: %v", what, err)
	}
}

// fakeDaemon answers the routes the Dashboard uses for one Project, shop.
type fakeDaemon struct {
	mu       sync.Mutex
	projects []api.Project
	changed  chan struct{} // closed and replaced at each change
}

func worktree(name string) api.Worktree {
	w := api.Worktree{Name: name, Path: "/src/shop", Main: name == "", Domain: "shop.localhost", State: "running",
		Declared:  []api.DeclaredProcess{{Name: "web", StartMode: "lazy", Primary: true, HTTP: true}},
		Processes: []api.Process{{Name: "web", State: "running"}},
		Setup:     &api.Setup{State: "ready"}}
	if name != "" {
		w.Path += "-" + name
		w.Domain = name + "." + w.Domain
		w.Merge = &api.MergeStatus{Branch: name, Merged: true, Clean: true}
	}
	w.PrimaryDomain = w.Domain
	return w
}

// change makes a change and tells the pages.
func (d *fakeDaemon) change(fn func(*api.Project)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fn(&d.projects[0])
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *fakeDaemon) setState(name, state string) {
	d.change(func(p *api.Project) {
		for i := range p.Worktrees {
			if p.Worktrees[i].Name == name {
				p.Worktrees[i].State = state
				p.Worktrees[i].Processes = nil
			}
		}
	})
}

func (d *fakeDaemon) routes() http.Handler {
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			d.mu.Lock()
			data, err := json.Marshal(api.ProjectList{Projects: d.projects})
			changed := d.changed
			d.mu.Unlock()
			if err != nil {
				panic(err)
			}
			fmt.Fprintf(w, "event: projects\ndata: %s\n\n", data)
			w.(http.Flusher).Flush()
			select {
			case <-changed:
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("GET /v1/plugins", func(w http.ResponseWriter, r *http.Request) { reply(w, api.PluginList{Plugins: []api.Plugin{}}) })
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, r *http.Request) { reply(w, api.Info{Recipe: "laravel"}) })
	mux.HandleFunc("POST /v1/worktree/remove", func(w http.ResponseWriter, r *http.Request) {
		var req api.RemoveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			panic(err)
		}
		name := strings.TrimPrefix(req.Worktree, "/src/shop-")
		if !req.Preview {
			d.change(func(p *api.Project) {
				for i, w := range p.Worktrees {
					if w.Name == name {
						p.Worktrees = append(p.Worktrees[:i:i], p.Worktrees[i+1:]...)
						return
					}
				}
			})
		}
		reply(w, api.RemoveResponse{Project: "shop", Worktree: worktree(name), DefaultBranch: "main", Branch: name,
			Merged: true, Clean: true, UnmergedCommits: []api.Commit{}, ChangedFiles: []api.ChangedFile{}})
	})
	return mux
}
