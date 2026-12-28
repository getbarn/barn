// Home, at /: everything a developer opens the Dashboard for on one page, in
// the order they need it. What failed (only when something did), the
// Worktrees they use as tiles, commits that arrived since they last looked,
// every Worktree by Project, then what can be cleaned up. While there is a
// search, only what it finds.
import { h } from "../dom.js";
import { glyph, icon } from "../icons.js";
import { age, count, num } from "../text.js";
import { broken, byLastUsed, hasWarnings, nameOf, newCommits, pinned, search, spare, statusLabels, statusOf } from "../worktrees.js";
import { appLink, button, command, fixButton, peekButton, pinButton, projectLabel, status, swatch } from "./parts.js";
import { onPhone } from "../motion.js";

const guidesURL = "https://github.com/getbarn/barn/tree/main/docs/guides";

// How much Home shows before a "Show all".
const maxFailures = 3;
const maxTiles = 9;
const maxTilesOnPhone = 6;
const maxNew = 4;
const maxPerProject = 12;
const maxFound = 24;

const byName = new Intl.Collator("en", { numeric: true }).compare;

export function home(dash) {
  if (dash.projects.length === 0) {
    return firstRun();
  }
  const { query } = dash.ui;
  return h("main", { class: "home", "data-k": "home" }, h("h1", { class: "sr" }, "Worktrees"),
    query.trim() ? found(dash, query) : [failures(dash), warnings(dash), h("div", { class: "now", "data-k": "now" }, recent(dash), fresh(dash)), everything(dash), cleanUp(dash)]);
}

function firstRun() {
  return h("main", { class: "first-run", "data-k": "first-run" }, h("h1", {}, "Link your first project"),
    h("p", {}, "Run this in any git repository. Barn finds its stack, prepares a database and serves it over HTTPS."),
    command("barn link"),
    h("p", {}, h("a", { class: "link", href: guidesURL, target: "_blank", rel: "noopener" }, "Read the guides")));
}

function failures(dash) {
  const failed = dash.items.filter(broken);
  if (failed.length === 0) {
    return "";
  }
  const all = dash.ui.allFailures;
  return h("section", { class: "failures", "data-k": "failures", "aria-label": "Failed" },
    h("h2", {}, `${count(failed.length, "worktree")} failed`),
    h("ul", {}, (all ? failed : failed.slice(0, maxFailures)).map((x) => {
      const why = dash.reason(x);
      return h("li", { "data-k": x.id },
        h("div", {}, h("b", {}, nameOf(x)), projectLabel(dash, x.p), h("p", { title: why }, why)),
        h("div", { class: "actions" }, peekButton(x, "logs", "See logs", "btn"), fixButton(dash, x, "quiet")));
    })),
    failed.length > maxFailures
      ? h("button", { type: "button", class: "link", "data-act": "failures", "aria-expanded": String(all) }, all ? "Show fewer" : `${num(failed.length - maxFailures)} more failed`)
      : "");
}

function warnings(dash) {
  const some = dash.projects.filter(hasWarnings);
  return some.length === 0 ? "" : h("p", { class: "warnings", "data-k": "warnings" }, icon("warning"),
    h("span", {}, `${count(some.length, "project")} ${some.length === 1 ? "has a warning" : "have warnings"}:`),
    some.map((p) => h("button", { type: "button", class: "link", "data-act": "project", "data-id": p.name, "aria-label": `Warnings of ${p.name}` }, p.name)));
}

// recent is the pinned Worktrees, then the ones used last. Their order stays
// as it was when the page opened, so nothing moves from under the pointer.
function recent(dash) {
  const pins = pinned(dash.items);
  const place = (x) => dash.ui.order.get(x.id) ?? -1;
  const rest = dash.items.filter((x) => !x.w.pinned && (!broken(x) || x.w.opened)).sort((a, b) => place(a) - place(b));
  const shown = [...pins, ...rest].slice(0, Math.max(pins.length, onPhone() ? maxTilesOnPhone : maxTiles));
  return h("section", {}, h("h2", {}, pins.length ? "Pinned and recent" : "Recent"), tiles(dash, shown));
}

function tiles(dash, items) {
  return h("ul", { class: "tiles" }, items.map((x) => h("li", { class: "tile", "data-k": x.id },
    appLink(x, h("b", { "data-fit": true }, nameOf(x)), { cls: "tile-name" }),
    pinButton(x),
    projectLabel(dash, x.p),
    h("div", { class: "tile-foot" }, status(statusOf(x.w)),
      h("span", {}, x.w.main ? "" : peekButton(x, "changes", "Changes"), peekButton(x, "logs", "Logs"))))));
}

function fresh(dash) {
  const some = dash.items.map((x) => ({ x, commits: newCommits(x) })).filter(({ commits }) => commits.length)
    .sort((a, b) => new Date(b.commits[0].time) - new Date(a.commits[0].time));
  return h("section", { class: "fresh" }, h("h2", {}, "New since you last opened them"), some.length === 0
    ? h("p", { class: "muted" }, "Nothing new.")
    : h("ul", {}, some.slice(0, maxNew).map(({ x, commits }) => h("li", { "data-k": x.id },
      appLink(x, [h("b", {}, nameOf(x)), h("span", {}, commits[0].subject)], { cls: "fresh-name" }),
      h("div", {}, h("span", { class: "num" }, `${age(commits[0].time)} ago`),
        peekButton(x, "changes", commits.length >= 5 ? "5+ new commits" : count(commits.length, "new commit")))))));
}

function everything(dash) {
  return h("section", { class: "all", "data-k": "all" }, h("h2", {}, "All worktrees"), dash.projects.map((p) => {
    const items = dash.items.filter((x) => x.p === p);
    const open = dash.ui.openProjects.has(p.name);
    const rows = (open ? [...items] : firstOf(items)).sort((a, b) => b.w.main - a.w.main || byName(nameOf(a), nameOf(b)));
    return h("div", { class: "all-project", "data-k": p.name },
      h("h3", {}, h("button", { type: "button", "data-act": "project", "data-id": p.name, "aria-label": `Project ${p.name}` },
        swatch(dash, p), h("span", { title: p.name }, p.name), icon("caret"))),
      h("div", {}, h("ul", {}, rows.map((x) => h("li", { "data-k": x.id, "data-status": statusOf(x.w) },
        appLink(x, [glyph(statusOf(x.w)), h("b", {}, nameOf(x)), h("span", { class: "sr" }, statusLabels[statusOf(x.w)])], { cls: "row-name" }),
        h("button", { type: "button", class: "icon-btn", "data-act": "peek", "data-id": x.id, "aria-label": `Changes, logs and details of ${nameOf(x)}` }, icon("caret"))))),
      items.length > maxPerProject
        ? h("button", { type: "button", class: "link", "data-act": "rows", "data-id": p.name, "aria-expanded": String(open),
          "aria-label": `${open ? "Show fewer" : `Show all ${num(items.length)}`} worktrees of ${p.name}` }, open ? "Show fewer" : `Show all ${num(items.length)}`)
        : ""));
  }));
}

// firstOf is the Worktrees of a long list that matter most: the main one,
// what is broken, then what was used last.
function firstOf(items) {
  const rank = (x) => (x.w.main ? 0 : broken(x) ? 1 : 2);
  return [...items].sort((a, b) => rank(a) - rank(b) || byLastUsed(a, b)).slice(0, maxPerProject);
}

function cleanUp(dash) {
  const n = spare(dash.items).length;
  return h("div", { class: "more", "data-k": "more" },
    n ? h("p", {}, `${count(n, "merged worktree")} can be removed. `, h("button", { type: "button", class: "link", "data-act": "tidy" }, "Choose which")) : "",
    h("p", {}, "To add another project, run ", h("code", {}, "barn link"), " in its folder. ",
      h("a", { class: "link", href: guidesURL, target: "_blank", rel: "noopener" }, "Guides")));
}

function found(dash, query) {
  const matches = search(dash.items, query);
  if (matches.length === 0) {
    return h("div", { class: "none", "data-k": "found" }, h("p", {}, `No worktree matches “${query.trim()}”.`), button("Clear search", { act: "clear" }));
  }
  const all = dash.ui.allFound === query;
  return h("section", { "data-k": "found" }, h("h2", {}, count(matches.length, "match", "matches")),
    tiles(dash, all ? matches : matches.slice(0, maxFound)),
    matches.length > maxFound && !all ? h("button", { type: "button", class: "link", "data-act": "found" }, `Show all ${num(matches.length)}`) : "");
}
