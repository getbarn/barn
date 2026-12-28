// The side panel of a Worktree: its Changes, Logs and Details.
import { h } from "../dom.js";
import { icon } from "../icons.js";
import { onPhone } from "../motion.js";
import { pluginBadges, pluginLinks } from "../pluginitems.js";
import { age, count, date, num } from "../text.js";
import { broken, nameOf, processesOf, processStatus, statusOf } from "../worktrees.js";
import { logs } from "./logs.js";
import { button, copyable, mainAction, note, pinButton, projectLabel, runButton, status } from "./parts.js";

const tabs = { changes: "Changes", logs: "Logs", details: "Details" };

// tabFor is the tab a Worktree opens on: the one asked for, or the one that
// most likely has what the developer came for.
export function tabFor(x, wanted) {
  if (!tabs[wanted] || (wanted === "changes" && x.w.main)) {
    return broken(x) || x.w.main ? "logs" : "changes";
  }
  return wanted;
}

export function worktreePanel(dash, x) {
  const { tab } = dash.route;
  const phone = onPhone();
  const changed = x.w.main ? 0 : x.w.merge.unmergedCount + x.w.merge.changedCount;
  return [
    h("header", { "data-k": "head" },
      phone ? h("button", { type: "button", class: "back", "data-act": "shut", "aria-label": "Back to worktrees" }, icon("caret")) : "",
      h("div", {}, h("h2", { "data-fit": true }, nameOf(x)),
        h("p", {}, projectLabel(dash, x.p), phone ? "" : status(statusOf(x.w)))),
      phone ? "" : mainAction(dash, x), pinButton(x),
      phone ? "" : h("button", { type: "button", class: "icon-btn", "data-act": "shut", "aria-label": "Close (Escape)" }, icon("close"))),
    h("div", { class: "tabs", "data-k": "tabs", role: "group", "aria-label": "Show" }, Object.entries(tabs).filter(([id]) => id !== "changes" || !x.w.main).map(([id, label]) =>
      h("button", { type: "button", "data-act": "tab", "data-id": id, "aria-pressed": String(id === tab) }, label,
        id === "changes" && changed ? h("span", { class: "num" }, num(changed)) : ""))),
    h("div", { class: "panel-body", "data-k": `${x.id} ${tab}` },
      phone && tab === "details" ? h("p", {}, status(statusOf(x.w))) : "",
      tab === "changes" ? changes(x) : tab === "logs" ? logs(dash, x) : details(dash, x)),
    phone ? h("footer", { "data-k": "foot" }, mainAction(dash, x)) : "",
  ];
}

function baseOf(p) {
  return p.defaultBranch || "the default branch";
}

// changes lists the Worktree's uncommitted files and the commits that aren't
// on its Project's Default Branch, each opening into its diff (diff.js).
function changes({ p, w }) {
  const m = w.merge;
  if (m.error) {
    return note("Barn couldn’t check this worktree",
      h("p", {}, "It may have commits or changes that exist nowhere else. Check it yourself before you remove it."), h("p", { class: "mono" }, m.error));
  }
  if (!m.changedCount && !m.unmergedCount) {
    return h("p", { class: "muted" }, `Everything here is on ${baseOf(p)} and nothing is uncommitted.`);
  }
  const opened = w.opened ? +new Date(w.opened) : 0;
  const more = (total, shown, what, git) => (total > shown ? h("p", { class: "muted" }, `and ${count(total - shown, `more ${what}`)}. Run `, h("code", {}, git), " in the worktree to see them all.") : "");
  return [
    m.changedCount ? [h("h3", {}, "Uncommitted"),
      m.changedFiles.map((f) => change(w, { path: f.path }, h("span", { class: "mono" }, f.path), h("em", { title: f.status }, fileState(f.status)))),
      more(m.changedCount, m.changedFiles.length, "file", "git status")] : "",
    m.unmergedCount ? [h("h3", {}, `Commits not on ${baseOf(p)}`),
      m.unmergedCommits.map((c) => change(w, { commit: c.hash }, h("span", { title: c.hash.slice(0, 12) }, c.subject),
        +new Date(c.time) > opened ? h("em", { class: "new" }, "New") : "", h("em", { class: "num", title: date(c.time) }, age(c.time)))),
      more(m.unmergedCount, m.unmergedCommits.length, "commit", "git log")] : "",
  ];
}

// change is one of those, which diff.js fills when it is opened.
function change(w, { path, commit }, ...summary) {
  return h("details", { class: "change", "data-k": path ? `file ${path}` : `commit ${commit}`, "data-dir": w.path, "data-path": path, "data-commit": commit },
    h("summary", {}, icon("caret"), summary), h("div", { "data-own": true, "data-diff": true }));
}

function fileState(s) {
  if (s === "??" || (s.includes("A") && s !== "AA")) {
    return "New";
  }
  return /U|AA|DD/.test(s) ? "Conflict" : s.includes("D") ? "Deleted" : s.includes("R") ? "Renamed" : "Changed";
}

function details(dash, x) {
  const { w } = x;
  const m = w.merge;
  const info = dash.info(w.path, w.setup.state);
  const plugins = [...pluginBadges(w), ...pluginLinks(w)];
  const domains = [w.primaryDomain, w.domain, ...w.aliases].filter((d, i, all) => d && all.indexOf(d) === i);
  const facts = [
    ["Address", domains.length ? domains.map((d) => copyable(d, `address ${d}`, `https://${d}`)) : "None"],
    info?.database ? ["Database", copyable(info.database.name, "database name")] : null,
    info?.buckets?.length ? [info.buckets.length === 1 ? "Bucket" : "Buckets", info.buckets.map((b) => copyable(b.name, `bucket name ${b.name}`))] : null,
    ["Folder", copyable(w.path, "folder")],
    m ? ["Branch", m.branch ? copyable(m.branch, "branch name") : "Not on a branch"] : null,
    w.created ? ["Created", h("time", { datetime: w.created }, `${age(w.created)} ago, ${date(w.created)}`)] : null,
    w.opened ? ["Last opened", h("time", { datetime: w.opened, title: date(w.opened) }, `${age(w.opened)} ago`)] : null,
    plugins.length ? ["Tools", h("span", { class: "tools" }, plugins)] : null,
  ].filter(Boolean);
  return [
    (w.setup.warnings ?? []).map((text) => note("", h("p", {}, text))),
    m?.locked ? note(m.lockReason ? `Locked: “${m.lockReason}”` : "Locked",
      h("p", {}, "Agents lock a worktree while they work in it, so Barn won’t remove it. Unlock it only if that work is done."),
      button("Unlock", { act: "unlock", id: x.id, busy: dash.pending.has(`unlock:${x.id}`) && "Unlocking…" })) : "",
    h("dl", { class: "facts" }, facts.map(([term, value]) => [h("dt", {}, term), h("dd", {}, value)])),
    h("h3", {}, "Processes"),
    w.declared.length ? "" : h("p", { class: "muted" }, info?.configError
      ? ["Barn can’t read this worktree’s config: ", h("span", { class: "mono" }, info.configError)]
      : "This worktree’s config declares no processes."),
    h("ul", { class: "list processes" }, processesOf(w).map((d) => processRow(dash, x, d))),
    w.actions?.length && w.setup.state === "ready" ? [h("h3", {}, "Commands"), commands(dash, w.path, w.actions)] : "",
    h("div", { class: "end" }, runButton(dash, x, { all: true }),
      w.main ? "" : button("Remove worktree", { act: "remove", id: x.id, cls: "quiet", icon: "remove", busy: dash.pending.has(`remove:${x.id}`) && "Checking…" })),
  ];
}

function processRow(dash, x, d) {
  const state = processStatus(x.w, d);
  const busy = dash.pending.has(`process:${x.id}:${d.name}`) || x.w.setup.state !== "ready" || x.w.state === "starting";
  const act = (label, action) => h("button", { type: "button", class: "text-btn", "data-act": "process", "data-id": x.id, "data-process": d.name, "data-do": action,
    "aria-label": `${label} ${d.name}`, disabled: busy }, label);
  const up = ["running", "restarting", "starting"].includes(state);
  return h("li", { "data-k": d.name }, h("span", {}, d.name),
    d.startMode === "always" || d.startMode === "manual" ? h("span", { class: "muted", title: d.startMode === "always" ? "Runs from when Barn starts" : "Only starts when you start it" }, d.startMode) : "",
    state === "failed" ? status("crashed", "Failed") : status(state),
    h("span", { class: "actions" },
      d.http && !d.primary && x.w.primaryDomain ? h("a", { class: "text-btn", href: `https://${d.name}.${x.w.primaryDomain}/`, target: "_blank", rel: "noopener", "aria-label": `Open ${d.name}` }, "Open") : "",
      up || state === "failed" ? act("Restart", "restart") : act("Start", "up"),
      up ? act("Stop", "down") : ""));
}

// commands are the buttons a Plugin's actions show, each running its command
// in the Worktree at dir.
export function commands(dash, dir, actions) {
  return h("div", { class: "commands" }, actions.map((a, i) => button(a.label, { act: "command", id: dir, attrs: { "data-index": i },
    busy: dash.pending.has(`command:${dir}:${i}`) && `${a.label}…` })));
}
