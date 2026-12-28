// Small pieces every view uses. A control says what it does with data-act,
// which app.js looks up in its actions, and what it acts on with data-id: a
// view only describes the page and never listens to anything itself.
import { h } from "../dom.js";
import { glyph, icon } from "../icons.js";
import { broken, nameOf, runs, statusLabels, statusOf } from "../worktrees.js";

// colors is how many Project colours style.css has. Red isn't one of them:
// red always means something failed.
const colors = 8;

// button is a button with a label. options: act and id, icon, cls ("primary",
// "quiet" or "danger"), aria (a longer name for screen readers), busy (the
// label shown, disabled, while its request is in flight), and data-* or other
// attributes in attrs.
export function button(label, { act, id, icon: name, cls = "", aria, busy, disabled, attrs = {} }) {
  return h("button", { type: "button", class: `btn ${cls}`.trim(), "data-act": act, "data-id": id, "aria-label": aria,
    disabled: Boolean(busy) || disabled, ...attrs }, name ? icon(name) : "", h("span", {}, busy || label));
}

export function status(state, label = statusLabels[state]) {
  return h("span", { class: "status", "data-status": state }, glyph(state), h("span", {}, label));
}

// swatch is the Project's colour, by its place in the list.
export function swatch(dash, p) {
  return h("i", { class: "swatch", "data-color": Math.max(0, dash.projects.findIndex((q) => q.name === p.name)) % colors, "aria-hidden": "true" });
}

export function projectLabel(dash, p) {
  return h("span", { class: "project" }, swatch(dash, p), h("span", { title: p.name }, p.name));
}

// appLink opens the Worktree's app in a new tab. A Worktree with no Domain
// has nothing to open, so it shows its details instead. row makes it one of
// the rows the arrow keys go through.
export function appLink(x, children, { cls = "", row = true } = {}) {
  return x.w.primaryDomain
    ? h("a", { class: cls, "data-id": x.id, "data-row": row, href: `https://${x.w.primaryDomain}/`, target: "_blank", rel: "noopener" }, children)
    : h("button", { type: "button", class: `${cls} bare`, "data-act": "peek", "data-id": x.id, "data-tab": "details", "data-row": row }, children);
}

export function openButton(x, cls = "") {
  return x.w.primaryDomain
    ? appLink(x, [icon("open"), h("span", {}, "Open")], { cls: `btn ${cls}`.trim(), row: false })
    : h("button", { type: "button", class: `btn ${cls}`.trim(), disabled: true, title: "This worktree has no address" }, icon("open"), h("span", {}, "Open"));
}

// peekButton opens the side panel on one of the Worktree's tabs.
const tabNames = { changes: "changes in", logs: "logs of", details: "details of" };
export function peekButton(x, tab, label, cls = "text-btn") {
  return h("button", { type: "button", class: cls, "data-act": "peek", "data-id": x.id, "data-tab": tab,
    "aria-label": `${label}: ${tabNames[tab]} ${nameOf(x)}` }, label);
}

export function pinButton(x, cls = "") {
  const on = Boolean(x.w.pinned);
  return h("button", { type: "button", class: `icon-btn pin ${cls}`.trim(), "data-act": "pin", "data-id": x.id, "aria-pressed": String(on),
    "aria-label": `Pin ${nameOf(x)} in ${x.p.name}`, title: on ? "Unpin" : "Pin" }, icon("pin"));
}

// runButton starts, stops or, after a failure, retries the Worktree.
export function runButton(dash, x, { cls = "", all = false } = {}) {
  const state = statusOf(x.w);
  const what = state === "failed" ? "Retry" : runs(x.w) ? "Stop" : "Start";
  const busy = dash.pending.has(`run:${x.id}`) ? { Retry: "Retrying…", Stop: "Stopping…", Start: "Starting…" }[what]
    : state === "preparing" ? "Preparing…" : x.w.state === "starting" ? "Starting…" : "";
  return button(all && what !== "Retry" ? `${what} all` : what, { act: "run", id: x.id, cls, busy,
    icon: what === "Stop" ? "stop" : "start", aria: `${what} ${nameOf(x)}` });
}

export function restartButton(dash, x, cls = "") {
  return button("Restart", { act: "restart", id: x.id, cls, icon: "start", aria: `Restart ${nameOf(x)}`,
    busy: dash.pending.has(`run:${x.id}`) && "Restarting…" });
}

// mainAction is what the panel offers first: opening the app, or trying
// again if there is none to open because preparing failed.
export function mainAction(dash, x) {
  return statusOf(x.w) === "failed" ? runButton(dash, x, { cls: "primary" }) : openButton(x, "primary");
}

// fixButton is what to do about a broken Worktree.
export function fixButton(dash, x, cls) {
  return broken(x) && statusOf(x.w) === "failed" ? runButton(dash, x, { cls }) : restartButton(dash, x, cls);
}

function copyIcons() {
  return [h("span", { class: "copy" }, icon("copy")), h("span", { class: "copied" }, icon("check"))];
}

// copyable is text with a button that copies it (or text, if it differs).
export function copyable(shown, what, text = shown) {
  return h("span", { class: "copyable" }, h("span", { class: "mono" }, shown),
    h("button", { type: "button", class: "icon-btn", "data-act": "copy", "data-text": text, "aria-label": `Copy ${what}` }, copyIcons()));
}

export function command(text) {
  return h("div", { class: "command" }, h("code", { tabindex: "0" }, text),
    h("button", { type: "button", class: "icon-btn", "data-act": "copy", "data-text": text, "aria-label": "Copy command" }, copyIcons()));
}

// note is a block that stands out from the text around it.
export function note(title, ...body) {
  return h("div", { class: "note" }, title ? h("b", {}, title) : "", body);
}

// table has a row per item: cells is each row's cells, key its data-k. On a
// phone each row becomes a block, its last cell (the buttons) at the end.
export function table(columns, rows) {
  return h("div", { class: "table-wrap" }, h("table", { class: "table" },
    h("thead", {}, h("tr", {}, columns.map((c) => h("th", { scope: "col" }, c || h("span", { class: "sr" }, "Actions"))))),
    h("tbody", {}, rows.map(({ key, cells }) => h("tr", { "data-k": key }, cells.map((c) => h("td", {}, c)))))));
}

export function pageTitle(title, ...end) {
  return h("div", { class: "page-title" }, h("h1", {}, title), end);
}
