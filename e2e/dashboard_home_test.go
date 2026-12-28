package e2e

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/api"
	"github.com/getbarn/barn/internal/clock"
	"github.com/getbarn/barn/internal/daemon"
	"github.com/getbarn/barn/internal/testkit"
)

// What the Dashboard's Home page needs Barn to remember: when each Worktree
// was last opened in a browser, and which Worktrees are pinned.

func TestAWorktreeRemembersWhenABrowserLastOpenedIt(t *testing.T) {
	t.Parallel()
	d, clk := idleDaemon(t)
	repo := routedProject(t, "home-opened")
	repo.AddWorktree("checkout")
	d.MustRunCLI(repo.Dir, "link")
	const main, checkout = "home-opened.localhost", "checkout.home-opened.localhost"

	// Requests that aren't a page load, such as an agent's curl or an app's
	// own fetch, don't count.
	d.GetServer("https://" + checkout + "/")
	if w := worktreeState(t, d, checkout); !w.Opened.IsZero() {
		t.Fatalf("opened %s by a request that wasn't a page load", w.Opened)
	}

	first := clk.Now()
	d.Navigate("https://" + checkout + "/")
	eventually(t, "the Worktree to be opened", func() bool { return worktreeState(t, d, checkout).Opened.Equal(first) })
	if w := worktreeState(t, d, main); !w.Opened.IsZero() {
		t.Errorf("opening checkout marked the main Worktree opened at %s", w.Opened)
	}

	// Again a moment later: the newest time is what counts.
	clk.Advance(5 * time.Second)
	second := clk.Now()
	d.Navigate("https://" + checkout + "/")
	eventually(t, "the later time", func() bool { return worktreeState(t, d, checkout).Opened.Equal(second) })

	d.Restart()
	if w := worktreeState(t, d, checkout); !w.Opened.Equal(second) {
		t.Errorf("after a restart, opened %s, want %s", w.Opened, second)
	}
}

func TestOpeningAnAliasOpensItsWorktree(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	repo := routedProject(t, "home-alias")
	wt := repo.AddWorktree("t3-1")
	d.MustRunCLI(repo.Dir, "link")
	d.MustRunCLI(wt.Dir, "worktree", "alias", "basket")

	d.Navigate("https://basket.home-alias.localhost/")

	eventually(t, "the Worktree to be opened", func() bool {
		return !worktreeState(t, d, "t3-1.home-alias.localhost").Opened.IsZero()
	})
}

func TestPinnedWorktreesStayPinnedInTheOrderTheyWerePinned(t *testing.T) {
	t.Parallel()
	clk := clock.NewFake(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC))
	const domain = "home-pins-dash.localhost"
	d := testkit.StartDaemon(t, testkit.WithClock(clk), func(c *daemon.Config) { c.DashboardDomain = domain })
	dash := "https://" + domain
	repo := routedProject(t, "home-pins")
	wt := repo.AddWorktree("checkout")
	d.MustRunCLI(repo.Dir, "link")
	events := projectEvents(t, d, dash+"/api/v1/events")

	pin := func(origin string, req api.PinRequest) (int, api.PinResponse) {
		t.Helper()
		status, body := dashboardRequest(t, d, http.MethodPost, dash+"/api/v1/worktree/pin", origin, req)
		var res api.PinResponse
		if status == http.StatusOK {
			if err := json.Unmarshal([]byte(body), &res); err != nil {
				t.Fatalf("%v\n%s", err, body)
			}
		}
		return status, res
	}
	if status, _ := pin("https://home-pins.localhost", api.PinRequest{Dir: wt.Dir, Pinned: true}); status != http.StatusForbidden {
		t.Fatalf("pinning from a Project's own app: status %d, want 403", status)
	}

	if status, res := pin(dash, api.PinRequest{Dir: wt.Dir, Pinned: true}); status != http.StatusOK || !res.Pinned || res.Worktree != wt.Dir {
		t.Fatalf("pin: status %d, %+v", status, res)
	}
	waitForEvent(t, events, "checkout pinned", func(l api.ProjectList) bool {
		w, _ := worktreeIn(l, "checkout.home-pins.localhost")
		return !w.Pinned.IsZero()
	})
	clk.Advance(time.Minute)
	pin(dash, api.PinRequest{Dir: repo.Dir, Pinned: true})
	clk.Advance(time.Minute)
	pin(dash, api.PinRequest{Dir: wt.Dir, Pinned: true}) // pinned already: keeps its place

	d.Restart()
	first, second := worktreeState(t, d, "checkout.home-pins.localhost"), worktreeState(t, d, "home-pins.localhost")
	if first.Pinned.IsZero() || !first.Pinned.Before(second.Pinned) {
		t.Fatalf("after a restart, pinned at %s then %s, want checkout first", first.Pinned, second.Pinned)
	}

	if _, res := pin(dash, api.PinRequest{Dir: wt.Dir}); res.Pinned {
		t.Fatalf("unpin: %+v", res)
	}
	if w := worktreeState(t, d, "checkout.home-pins.localhost"); !w.Pinned.IsZero() {
		t.Errorf("still pinned at %s", w.Pinned)
	}
}
