# Design

Rules for Barn's own interface (the Dashboard). The website's rules are in `DESIGN.md` in getbarn/website. Each comment holds the date and the words the rule came from.

## Identity

- **Barn uses the Transit identity: Overpass, near-black, the branching "b" mark. Never use literal farm imagery (barns, wood, lamps, quilts).**
  Why: farm imagery says nothing about what Barn does.
  <!-- 2026-12-28: rejected Quilt, Lamplight and Plank, then "I'm liking the 'Transit' version!" -->
- **The Dashboard never draws Worktrees as branch lines and stations.** That map belongs to the website.
  Why: it doesn't work as an interface for managing Worktrees.
  <!-- 2026-12-28: "in the dashboard, I don't think worktree interface works here! Please make something different" -->

## Layout

- **Every screen gets a phone layout in the same change as the desktop one.**
  Why: people open Barn on their phone too.
  <!-- 2026-12-28: "Update dashboard for mobile view as well" -->
- **Order every Dashboard screen by how often developers need each thing: open a Worktree, check its status, see what failed, read logs, review changes, then everything else.** Never put a common task behind a click that a rarer one doesn't need.
  Why: it makes the Dashboard more functional.
  <!-- 2026-12-28: "create prototypes based on the usage ranking so that it is more functional!" -->
- **Side panels slide over the page. Opening, closing or resizing one never moves or resizes the content behind it.**
  Why: you lose your place when what you were reading moves.
  <!-- 2026-12-28: "One thing that I don't like is the layout shift when the sidebar is opened" -->

## Color

- **Colour in the Dashboard means status (running, failed, new commits), never which Project something belongs to.** A Project is marked by its initials, at most two letters, in a grey tile.
  Why: a colour for each Project distracts from the status of the Worktrees.
  <!-- 2026-12-28: "I see multiple colors on the screen and it distracts me from seeing the status of worktrees", then "max 2 letters initial?" and "go ahead" -->

## Interaction

- **While a side panel is open, the page behind it is dimmed by 22% and `inert`. A click anywhere outside only closes the panel, and never activates what is under it.** This is for side panels, not menus.
  Why: a click meant to dismiss the panel shouldn't open something else.
  <!-- 2026-12-28: "make the background a bit dim?", then "Let's make clicking anywhere outside the sidebar close the sidebar i.e. make links unclickable on the background" -->
- **On desktop, every side panel can be resized by dragging its inner edge or with the arrow keys, from 400px up to the window less 120px.** The width is remembered, and a double-click on the edge resets it to 620px. On phones the panel fills the screen.
  Why: logs and diffs need more room than details do.
  <!-- 2026-12-28: "can we allow the sidebar width to be realizable?" (resizable) -->

## Typography

- **A Worktree or branch name that doesn't fit loses its middle, never its end. The full name shows on hover.**
  Why: agents' branch names often differ only at the end.
  <!-- 2026-12-28: "fix all", approving this proposal -->

## Motion

- **Keyboard actions never animate, and tile hover is instant.**
  Why: the Dashboard is used many times a day, so motion must never make you wait.
  <!-- 2026-12-28: "all", then "execute", approving this proposal -->
- **Every control reacts the moment it is pressed.** Buttons shrink with `scale(0.97)` over 150ms. Tiles change colour and don't shrink.
  Why: a press with no response feels like it didn't land, above all on a phone, where there is no hover.
  <!-- 2026-12-28: "all", then "execute", approving this proposal -->
- **Side panels take 260ms in and 200ms out on `cubic-bezier(0.32, 0.72, 0, 1)`, and the dim matches them. Dialogs take 200ms in and 150ms out on `cubic-bezier(0.19, 1, 0.22, 1)`, and the backdrop matches them.** With reduced motion they only fade.
  Why: closing is faster than opening because you have already decided, and motion must never make you wait.
  <!-- 2026-12-28: "all", then "execute", approving this proposal -->

## Copy

- **A heading must make sense without the text below it. Never use a number the page hasn't explained.**
  Why: readers couldn't tell what "Leave twenty open" or "the seventeen branches you forgot about" meant.
  <!-- 2026-12-28: "What does 'Leave twenty open' even mean?" -->
