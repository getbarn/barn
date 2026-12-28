// The Dashboard's core: it holds what the daemon says, draws the page the URL
// names, and does what the page's controls ask.
//
// Everything on the page follows from three things: the daemon's live events
// (dash.projects and so on), the URL (dash.route) and what the developer has
// typed or unfolded (dash.ui). A change to any of them calls render, which
// asks the views (views/) for the whole page and patches the document to
// match (patch in dom.js). So views are functions from dash to elements, and
// never change the page themselves.
//
// A control names what it does with data-act, one of actions below, and what
// it does it to with data-id. To add one, give a view the button and add the
// action here. To add a page, add it to views/pages.js, to pages in router.js
// and, if it belongs in the bar, to nav below.
//
// What the views get in dash:
//   projects, items   the Projects, and every Worktree as { p, w, id }
//                     (worktrees.js)
//   item(path)        the Worktree at path
//   services, orphans, plugins, daemon
//                     the machine's state; null until it is known
//   info(path, setup) more on one Worktree (GET /v1/info), read when first
//                     asked for and again when its setup state changes; null
//                     until it is known
//   reason(item)      one line on why a Worktree is broken
//   route             what the URL names (router.js)
//   ui                { query, allFailures, allFound, openProjects, order }
//   pending           the keys of the requests in flight, such as
//                     "run:<path>", to show a control as busy
//   report(message)   shows an error over the page until it is dismissed
import * as api from "./api.js";
import { ask, show } from "./dialog.js";
import { loadDiff } from "./diff.js";
import { h, patch } from "./dom.js";
import { fitNames } from "./fit.js";
import { icon, mark } from "./icons.js";
import { follow, forgetReasons, reason, shownText } from "./logfeed.js";
import { onPhone } from "./motion.js";
import { hidePanel, mountPanel, panelOpen, showPanel } from "./panel.js";
import { runAction } from "./pluginitems.js";
import { removeMerged, removeWorktree } from "./remove.js";
import { logsHref, ownLink, panelHref, parse, projectHref } from "./router.js";
import { count } from "./text.js";
import { home } from "./views/home.js";
import { pages, toHome } from "./views/pages.js";
import { projectPanel } from "./views/project.js";
import { tabFor, worktreePanel } from "./views/worktree.js";
import { byLastUsed, inState, itemsOf, nameOf, runs, spare, statusOf } from "./worktrees.js";

const $ = (selector) => document.querySelector(selector);
const page = $("#page");
const search = $("#search");
const menu = $(".menu");

const nav = [["/services", "Services"], ["/orphans", "Orphans"], ["/plugins", "Plugins"], ["/devices", "Other devices"]];

const dash = {
  projects: null, // null until the daemon has said
  items: [],
  services: null,
  orphans: null,
  plugins: null,
  daemon: null,
  route: parse(new URL(location.href)),
  ui: { query: "", allFailures: false, allFound: null, openProjects: new Set(), order: new Map() },
  pending: new Set(),
  item: (path) => dash.items.find((x) => x.id === path) ?? null,
  info,
  reason: (x) => reason(x, render),
  report(message) {
    $("#report").hidden = !message;
    $("#report p").textContent = message;
  },
};

// Drawing

let firstRender = true;
let opener = null; // the control that opened the panel, which gets the focus back

function render() {
  if (!dash.projects) {
    return;
  }
  const { route } = dash;
  const active = document.activeElement;
  const target = panelTarget();
  const other = pages[route.page];
  if (other) {
    patch(page, [h("main", { class: `machine ${other.wide ? "wide" : ""}`.trim(), "data-k": route.page },
      route.page === "logs" ? "" : toHome(), other.view(dash))]);
  } else {
    patch(page, [home(dash)]);
  }
  if (target?.x) {
    route.tab = tabFor(target.x, route.tab);
    showPanel(target.x.id, nameOf(target.x), worktreePanel(dash, target.x), firstRender);
  } else if (target?.p) {
    showPanel(`project ${target.p.name}`, `Project ${target.p.name}`, projectPanel(dash, target.p), firstRender);
  } else if (panelOpen()) {
    hidePanel();
    focusBack();
  }
  document.title = [target?.x ? nameOf(target.x) : target?.p?.name ?? other?.title, "Barn"].filter(Boolean).join(" · ");
  $(".find").hidden = dash.projects.length === 0;
  for (const a of document.querySelectorAll(".bar nav a")) {
    if (a.pathname === location.pathname) {
      a.setAttribute("aria-current", "page");
    } else {
      a.removeAttribute("aria-current");
    }
  }
  fitNames();
  follow();
  // What had the focus was moved, such as a tile that was just pinned, or is
  // gone, such as a Worktree that was just removed.
  if (active !== document.body && document.activeElement === document.body) {
    if (active.isConnected) {
      active.focus({ preventScroll: true });
    } else {
      focusBack();
    }
  }
  firstRender = false;
}

// panelTarget is what the URL opens the panel on: { x } a Worktree, { p } a
// Project, or null. If it names one that is gone, Home shows instead.
function panelTarget() {
  const { route } = dash;
  if (route.project === null) {
    return null;
  }
  const p = dash.projects.find((q) => q.name === route.project);
  if (p && route.worktree === null) {
    return { p };
  }
  const x = p && dash.items.find((y) => y.p === p && (route.worktree === "" ? y.w.main : y.w.name === route.worktree));
  if (x) {
    return { x };
  }
  if (firstRender) {
    dash.report(p ? `${p.name} has no worktree named ${route.worktree} any more.` : `Barn has no project named ${route.project}.`);
  }
  history.replaceState(null, "", "/");
  dash.route = parse(new URL(location.href));
  return null;
}

function focusBack() {
  if (panelOpen()) {
    $("#panel").focus({ preventScroll: true });
  } else if (opener?.isConnected) {
    opener.focus({ preventScroll: true });
  } else {
    focusSearch();
  }
}

// focusSearch puts the cursor in the search, except on a phone, where the
// keyboard would cover the page.
function focusSearch() {
  if (!onPhone()) {
    search.focus({ preventScroll: true });
  }
}

// keepOrder settles the order of Home's recent Worktrees. It changes only
// while nobody is looking, so a tile never moves from under the pointer.
function keepOrder() {
  dash.ui.order = new Map([...dash.items].sort(byLastUsed).map((x, i) => [x.id, i]));
}

// Going places

function go(href, { replace = false } = {}) {
  const url = new URL(href, location.href);
  if (url.href !== location.href) {
    history[replace ? "replaceState" : "pushState"](null, "", url.href);
  }
  arrive();
}

function arrive() {
  const from = dash.route.page;
  dash.route = parse(new URL(location.href));
  menu.open = false;
  dash.report("");
  if (from !== dash.route.page) {
    keepOrder();
    opener = null;
  }
  render();
}

window.addEventListener("popstate", arrive);

function closePanel() {
  if (panelOpen()) {
    go("/");
  }
}

function setQuery(query) {
  search.value = query;
  dash.ui.query = query;
}

// Doing things

// during does fn with key pending, so its control shows as busy, and reports
// what goes wrong.
async function during(key, fn) {
  if (dash.pending.has(key)) {
    return;
  }
  dash.pending.add(key);
  render();
  try {
    await fn();
  } catch (err) {
    dash.report(err.message);
  } finally {
    dash.pending.delete(key);
    render();
  }
}

function control(x, action, process = "") {
  return api.post(`/v1/worktree/${action}`, { dir: x.w.path, process });
}

// actions are what controls can do, by data-act. Each gets the control and
// its data-id.
const actions = {
  peek(el, id) {
    opener = el;
    go(panelHref(dash.item(id), tabFor(dash.item(id), el.dataset.tab)));
  },
  project(el, id) {
    opener = el;
    go(projectHref({ name: id }));
  },
  shut: closePanel,
  tab(el, id) {
    go(panelHref(panelTarget().x, id), { replace: true });
  },
  "logs-of"(el, id) {
    go(dash.route.page === "logs" ? logsHref(dash.route.dir, id) : panelHref(panelTarget().x, "logs", id), { replace: true });
  },
  async pin(el, id) {
    const { w } = dash.item(id);
    const before = w.pinned;
    w.pinned = before ? undefined : new Date().toISOString();
    render();
    try {
      await api.post("/v1/worktree/pin", { dir: w.path, pinned: !before });
    } catch (err) {
      w.pinned = before;
      dash.report(err.message);
      render();
    }
  },
  run(el, id) {
    const x = dash.item(id);
    during(`run:${id}`, () => (statusOf(x.w) === "failed"
      ? api.post("/v1/worktree/ready", { dir: x.w.path, retry: true })
      : control(x, runs(x.w) ? "down" : "up")));
  },
  restart(el, id) {
    const x = dash.item(id);
    during(`run:${id}`, async () => {
      for (const process of inState(x.w, "failed")) {
        await control(x, "restart", process);
      }
    });
  },
  process(el, id) {
    const { process, do: action } = el.dataset;
    during(`process:${id}:${process}`, () => control(dash.item(id), action, process));
  },
  command(el, id) {
    const target = panelTarget();
    const { index } = el.dataset;
    during(`command:${id}:${index}`, () => runAction((target.x?.w ?? target.p).actions[index], id));
  },
  unlock(el, id) {
    const { p, w } = dash.item(id);
    during(`unlock:${id}`, () => api.post("/v1/worktree/unlock", { dir: p.path, worktree: w.path }));
  },
  remove(el, id) {
    during(`remove:${id}`, () => removeWorktree(dash, dash.item(id)));
  },
  unlink(el, id) {
    const p = dash.projects.find((q) => q.name === id);
    const one = p.worktrees.length === 1;
    ask({
      title: `Unlink ${p.name}?`,
      body: [`Barn stops its ${one ? "worktree" : `${p.worktrees.length} worktrees`} and no longer serves ${one ? "it" : "them"}. Your files stay as they are, including .env.`,
        "Its databases and buckets go to Orphans and are dropped in 24 hours, unless you link the project again."],
      action: "Unlink project",
      busy: "Unlinking…",
      run: () => api.del("/v1/projects?" + new URLSearchParams({ dir: p.path })),
    });
  },
  tidy() {
    removeMerged(dash, spare(dash.items).sort(byLastUsed).reverse());
  },
  service(el, id) {
    const up = dash.services.find((s) => s.name === id).state === "running";
    during(`service:${id}`, () => api.post(`/v1/services/${up ? "stop" : "start"}`, { name: id }));
  },
  drop(el, id) {
    during(`drop:${id}`, () => drop(id));
  },
  async copy(el) {
    try {
      await navigator.clipboard.writeText(el.dataset.text ?? shownText());
    } catch {
      dash.report("The browser didn’t let Barn copy that.");
      return;
    }
    el.toggleAttribute("data-copied", true);
    $("#announce").textContent = "Copied";
    setTimeout(() => {
      el.removeAttribute("data-copied");
      $("#announce").textContent = "";
    }, 1500);
  },
  failures() {
    dash.ui.allFailures = !dash.ui.allFailures;
    render();
  },
  rows(el, id) {
    const { openProjects } = dash.ui;
    if (!openProjects.delete(id)) {
      openProjects.add(id);
    }
    render();
  },
  found() {
    dash.ui.allFound = dash.ui.query;
    render();
  },
  clear() {
    setQuery("");
    render();
    focusSearch();
  },
};

// drop drops the Orphan id ("<service>/<name>") now, or with "" everything
// `barn gc` would: also copies that parallel tests left, which aren't on the
// page. What it lists is exactly what it drops.
async function drop(id) {
  let list = dash.orphans.filter((o) => `${o.service}/${o.database}` === id);
  if (!id) {
    const preview = await api.post("/v1/gc", { preview: true });
    dash.report((preview.errors ?? []).join("\n"));
    list = preview.orphans;
    if (list.length === 0) {
      show({ title: "Nothing to drop", body: ["No database or bucket is waiting to be dropped."] });
      return;
    }
  }
  const one = list.length === 1;
  await ask({
    title: id ? `Drop ${list[0].database}?` : `Drop ${count(list.length, "orphan")} now?`,
    body: [id ? "" : h("ul", { class: "lost", tabindex: "0" }, list.map((o) => h("li", {}, h("span", { class: "mono" }, o.database), h("small", {}, o.since ? o.service : "left by parallel tests")))),
      `${one ? "Its" : "Their"} data can’t be brought back.`],
    action: one ? "Drop it" : `Drop ${count(list.length, "orphan")}`,
    busy: "Dropping…",
    async run() {
      const res = await api.post("/v1/gc", { databases: list.map((o) => ({ service: o.service, database: o.database })) });
      if (res.errors?.length) {
        throw new Error(res.errors.join("\n"));
      }
    },
  });
}

// Listening to the developer

document.addEventListener("click", (e) => {
  const el = e.target.closest?.("[data-act]");
  if (el && !el.disabled) {
    actions[el.dataset.act](el, el.dataset.id);
    return;
  }
  const href = ownLink(e);
  if (href) {
    e.preventDefault();
    const from = dash.route.page;
    if (e.target.closest(".home-link")) {
      setQuery("");
    }
    go(href);
    if (from !== dash.route.page) {
      window.scrollTo(0, 0);
    }
  }
});

document.addEventListener("pointerdown", (e) => {
  if (menu.open && !menu.contains(e.target)) {
    menu.open = false;
  }
});

// toggle doesn't bubble, so catch it on the way down.
document.addEventListener("toggle", (e) => {
  if (e.target.matches?.("details.change") && e.target.open) {
    loadDiff(e.target);
  }
}, true);

// Neither does close. A dialog gives the focus back to what opened it, which
// may be what the dialog removed.
document.addEventListener("close", (e) => {
  if (e.target.matches?.("dialog") && document.activeElement === document.body) {
    focusBack();
  }
}, true);

search.addEventListener("input", () => {
  dash.ui.query = search.value;
  if (dash.route.page === "home") {
    render();
  } else {
    go("/");
  }
});

document.addEventListener("keydown", (e) => {
  if ($("dialog[open]") || e.metaKey || e.altKey) {
    return;
  }
  const active = document.activeElement;
  const typing = active === search;
  const inField = active.matches("input, textarea");
  if (((e.key === "/" && !inField) || (e.key === "k" && e.ctrlKey)) && !$(".find").hidden) {
    e.preventDefault();
    closePanel();
    search.focus();
    search.select();
    return;
  }
  if (e.ctrlKey) {
    return;
  }
  const rows = [...page.querySelectorAll("[data-row]")];
  const at = rows.indexOf(active);
  if (e.key === "Escape") {
    if (menu.open) {
      menu.open = false;
      menu.querySelector("summary").focus();
    } else if (panelOpen()) {
      e.preventDefault();
      closePanel();
    } else if (typing && search.value) {
      e.preventDefault();
      setQuery("");
      render();
    }
  } else if ((e.key === "ArrowDown" || e.key === "ArrowUp") && (typing || at >= 0)) {
    e.preventDefault();
    const next = e.key === "ArrowDown" ? at + 1 : at - 1;
    if (next < 0) {
      search.focus();
    } else {
      rows[Math.min(next, rows.length - 1)]?.focus();
    }
  } else if (e.key === "Enter" && (typing || at >= 0)) {
    const row = typing ? rows[0] : active;
    if (row && e.shiftKey) {
      e.preventDefault();
      opener = row;
      const x = dash.item(row.dataset.id);
      go(panelHref(x, tabFor(x)));
    } else if (row && typing) {
      e.preventDefault();
      row.click();
    }
  }
});

window.addEventListener("resize", render);
document.addEventListener("visibilitychange", () => {
  if (!document.hidden) {
    keepOrder();
    render();
  }
});
setInterval(render, 60_000); // "5m ago" goes on
document.fonts.ready.then(render); // names fit differently in the real font

// Listening to the daemon

const infos = new Map(); // Worktree path -> { setup, info }

function info(path, setup) {
  let entry = infos.get(path);
  if (entry?.setup !== setup) {
    entry = { setup, info: entry?.info ?? null };
    infos.set(path, entry);
    api.get("/v1/info?" + new URLSearchParams({ dir: path })).then((got) => {
      entry.info = got;
      render();
    }, () => {}); // what it adds is left out
  }
  return entry.info;
}

const events = new EventSource("/api/v1/events");
events.addEventListener("open", () => ($("#connection").hidden = true));
events.addEventListener("error", () => ($("#connection").hidden = false));

function on(name, fn) {
  events.addEventListener(name, (e) => {
    fn(JSON.parse(e.data));
    render();
  });
}

on("projects", (list) => {
  const first = dash.projects === null;
  dash.projects = list.projects;
  dash.items = itemsOf(list.projects);
  forgetReasons(dash.items);
  loadPlugins();
  if (first) {
    keepOrder();
    if (dash.route.page === "home" && dash.route.project === null) {
      $(".find").hidden = list.projects.length === 0;
      focusSearch();
    }
  }
});
on("services", (list) => (dash.services = list.services));
on("orphans", (list) => (dash.orphans = list.orphans));
on("daemon", (got) => {
  dash.daemon = got;
  // When the Root Domain changes the Dashboard moves with it, and the name
  // this page was opened at stops being served: say where it is now.
  const url = got.dashboard ? new URL(got.dashboard) : null;
  const moved = url && url.hostname !== location.hostname;
  $("#moved").hidden = !moved;
  if (moved) {
    $("#moved").replaceChildren(`Your worktrees are now under ${got.rootDomain}, and this page is at `, h("a", { class: "link", href: url.href }, url.href), ".");
  }
});

// Plugins aren't a live event. Linking a Project can fetch some, so read them
// again when Projects change, at most once a minute.
let pluginsReadAt = 0;

async function loadPlugins() {
  if (Date.now() - pluginsReadAt < 60_000) {
    return;
  }
  pluginsReadAt = Date.now();
  try {
    dash.plugins = (await api.get("/v1/plugins")).plugins;
    render();
  } catch (err) {
    dash.report(err.message);
  }
}

// Setting up the parts of the page that are always there

$(".home-link").append(mark(), h("b", {}, "Barn"));
$(".find").prepend(icon("search"));
$(".menu summary").append(icon("menu"));
$("#report button").append(icon("close"));
$("#report button").addEventListener("click", () => dash.report(""));
for (const el of document.querySelectorAll(".bar nav")) {
  el.append(...nav.map(([href, label]) => h("a", { href }, label)));
}
mountPanel(closePanel);
