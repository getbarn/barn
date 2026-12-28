// A Worktree's output, in its panel's Logs tab and on a page of its own at
// /logs?dir=<Worktree path>[&process=<name>]. The lines themselves are
// logfeed.js's: this draws what is around them.
import { h } from "../dom.js";
import { icon } from "../icons.js";
import { logsHref, panelHref } from "../router.js";
import { join, plain } from "../text.js";
import { inState, nameOf, processesOf, statusOf, stepOf } from "../worktrees.js";
import { fixButton, openButton, pageTitle, projectLabel, status } from "./parts.js";

export function logs(dash, x, { page = false } = {}) {
  const { w } = x;
  const state = statusOf(w);
  const trouble = problem(w, state);
  // The panel's own button already retries preparing.
  const fix = state === "crashed" || (state === "failed" && page) ? fixButton(dash, x, "") : "";
  if (state === "failed") {
    // Nothing runs until it is prepared, so its output is the failed step's.
    const lines = (w.setup.output ?? []).map(plain);
    return [trouble, w.setup.error ? h("p", { class: "mono" }, w.setup.error) : "",
      h("div", { class: "log-bar" }, fix, copyButton(`Worktree: ${w.path}\n${w.setup.step} failed: ${w.setup.error ?? ""}\n${lines.join("\n")}`)),
      lines.length ? h("pre", { class: "log", tabindex: "0", "aria-label": "Output" }, lines.map((l) => h("span", { class: "line" }, l || " "))) : "",
      h("p", { class: "muted" }, "Fix it, then press Retry, or run ", h("code", {}, "barn worktree ready --retry"), " in the worktree.")];
  }
  const { process } = dash.route;
  const names = [...new Set([...processesOf(w).map((d) => d.name), ...(process ? [process] : [])])];
  return [trouble, fix ? h("p", {}, fix) : "",
    h("div", { class: "log-bar" },
      names.length > 1 ? h("div", { class: "chips", role: "group", "aria-label": "Process" }, ["", ...names].map((name) =>
        h("button", { type: "button", class: "chip", "data-act": "logs-of", "data-id": name, "aria-pressed": String(name === process) }, name || "All"))) : "",
      h("span", { class: "actions" }, page ? "" : h("a", { class: "btn quiet", href: logsHref(w.path, process) }, "Full page"), copyButton())),
    // logfeed.js fills these two.
    h("pre", { class: page ? "log full" : "log", "data-k": `log ${w.path} ${process}`, "data-own": true, "data-log": w.path, "data-process": process,
      tabindex: "0", role: "log", "aria-live": "off", "aria-label": "Output" }),
    h("p", { class: "muted log-note", role: "status", "data-own": true, "data-log-note": true })];
}

// copyButton copies text, or without it the output on show.
function copyButton(text) {
  return h("button", { type: "button", class: "btn", "data-act": "copy", "data-text": text ?? false }, icon("copy"),
    h("span", { class: "swap" }, h("span", { class: "copy" }, "Copy for your agent"), h("span", { class: "copied" }, "Copied")));
}

function problem(w, state) {
  if (state === "failed") {
    return h("p", { class: "trouble" }, h("b", {}, stepOf(w)), " failed while Barn was preparing this worktree.");
  }
  if (state === "crashed") {
    const down = inState(w, "failed");
    const primary = w.declared.some((d) => d.primary && down.includes(d.name));
    return h("p", { class: "trouble" }, h("b", {}, join(down)), ` stopped and Barn isn’t restarting ${down.length > 1 ? "them" : "it"}. `,
      primary ? "The site won’t open until it runs." : "The site still opens.");
  }
  if (state === "restarting") {
    return h("p", { class: "trouble" }, h("b", {}, join(inState(w, "restarting"))), " keeps stopping, so Barn is restarting it.");
  }
  if (state === "preparing" && w.setup.step) {
    return h("p", {}, "Barn is preparing this worktree: ", h("b", {}, stepOf(w)), ".");
  }
  return "";
}

export function logsPage(dash) {
  const { dir } = dash.route;
  const x = dash.item(dir);
  if (x) {
    return [h("a", { class: "link to-home", href: panelHref(x, "logs") }, icon("caret"), "Worktrees"),
      pageTitle(`${nameOf(x)} logs`, openButton(x)), h("p", { class: "under-title" }, projectLabel(dash, x.p), status(statusOf(x.w))), logs(dash, x, { page: true })];
  }
  return [h("a", { class: "link to-home", href: "/" }, icon("caret"), "Worktrees"), pageTitle("Logs"),
    h("p", { class: "lede" }, dir ? "Barn has no worktree there any more. Choose another:" : "Choose a worktree to follow its output."),
    h("ul", { class: "list" }, dash.items.map((y) => h("li", { "data-k": y.id }, h("a", { class: "link", href: logsHref(y.id) }, nameOf(y)), projectLabel(dash, y.p))))];
}
