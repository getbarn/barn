// Removing linked Worktrees.
//
// removeWorktree asks the daemon what removing one would lose (POST
// /v1/worktree/remove with preview), shows that, and once confirmed sends
// back exactly what the dialog showed: its branch, every unmerged commit and
// every changed file. The daemon refuses if the Worktree has changed since
// (worktree_changed) or is locked, and then nothing is removed.
//
// removeMerged offers the merged, clean Worktrees nobody uses. Each is sent
// as its path and branch, and the daemon removes one only if it is still on
// that branch, merged and clean.
import * as api from "./api.js";
import { ask } from "./dialog.js";
import { h } from "./dom.js";
import { age, count, date, join } from "./text.js";
import { nameOf } from "./worktrees.js";

const code = (text) => h("code", {}, text);
const mono = (text) => h("span", { class: "mono" }, text);

// removeWorktree asks about and removes Worktree x. It resolves true if x was
// removed, and throws if the daemon can't say what removing it would lose.
export async function removeWorktree(dash, x) {
  const target = { dir: x.p.path, worktree: x.w.path };
  const p = await api.post("/v1/worktree/remove", { ...target, preview: true });
  const deleteBranch = h("input", { type: "checkbox" });
  const locked = Boolean(p.locked);
  return ask({
    title: `Remove ${locked ? "locked worktree " : ""}${nameOf(x)}?`,
    body: [locked ? lockNote(p) : "", losses(p, deleteBranch), effects(p, deleteBranch), p.warnings ?? []],
    action: [locked ? "Unlock and " : "", p.clean ? (locked ? "remove" : "Remove worktree") : locked ? "discard changes" : "Discard changes and remove"].join(""),
    busy: "Removing…",
    also: locked ? { label: "Only unlock", busy: "Unlocking…", run: () => api.post("/v1/worktree/unlock", target) } : undefined,
    async run() {
      const res = await api.post("/v1/worktree/remove", {
        ...target,
        branch: p.branch ?? "",
        unmergedCommits: p.unmergedCommits.map((c) => c.hash),
        changedFiles: p.changedFiles.map((f) => f.path),
        deleteBranch: deleteBranch.checked,
        unlock: locked,
      }).catch((err) => {
        if (err.code === "worktree_changed") {
          err.message += " Close this and choose Remove again to see what it has now.";
        }
        throw err;
      });
      dash.report((res.warnings ?? []).join("\n"));
    },
  });
}

function lockNote(p) {
  return h("p", {}, h("b", {}, p.lockReason ? `Locked: “${p.lockReason}”.` : "It is locked."),
    " Agents lock a worktree while they work in it. Unlock it only if that work is done.");
}

// losses says what goes for good, listing every commit and file: this is the
// last time they can be seen.
function losses(p, deleteBranch) {
  const base = p.defaultBranch || "the default branch";
  const files = p.changedFiles.length;
  const commits = p.unmergedCommits.length;
  if (p.merged && p.clean) {
    return h("p", {}, `Its work is on ${base} and nothing is uncommitted.`);
  }
  return [
    files ? [h("p", {}, h("b", { class: "bad" }, `${count(files, "uncommitted change")} will be lost.`), " Nothing can bring ", files === 1 ? "it" : "them", " back."),
      h("ul", { class: "lost", tabindex: "0" }, p.changedFiles.map((f) => h("li", {}, mono(f.path))))] : "",
    commits ? [p.branch
      ? h("p", {}, h("b", {}, `${count(commits, "commit")} on `, code(p.branch), ` ${commits === 1 ? "isn’t" : "aren’t"} on ${base}.`), " A squash-merged branch also shows up here.")
      : h("p", {}, h("b", { class: "bad" }, `${count(commits, "commit")} will be lost.`), ` ${commits === 1 ? "It isn’t" : "They aren’t"} on any branch or on ${base}.`),
    h("ul", { class: "lost", tabindex: "0" }, p.unmergedCommits.map((c) => h("li", { title: `${c.hash.slice(0, 12)}, ${date(c.time)}` }, h("span", {}, c.subject), h("small", {}, age(c.time))))),
    p.branch ? h("label", { class: "check" }, deleteBranch, h("span", {}, "Also delete the branch ", code(p.branch), commits === 1 ? ", and this commit with it" : ", and these commits with it")) : ""] : "",
  ];
}

// effects says what else removing it does.
function effects(p, deleteBranch) {
  const el = h("p", {});
  const update = () => {
    const branch = !p.branch || p.branch === p.defaultBranch ? "" : p.merged || deleteBranch.checked ? [" and the branch ", code(p.branch)] : [" and keeps the branch ", code(p.branch)];
    const orphans = p.orphans ?? [];
    el.replaceChildren(...["Barn stops its processes, deletes its folder", ...[branch].flat(), ". ",
      ...(orphans.length ? [...kinds(orphans), ` ${orphans.length === 1 ? "waits" : "wait"} in Orphans for ${grace(orphans[0])} hours, then ${orphans.length === 1 ? "is" : "are"} dropped.`] : [])]);
  };
  deleteBranch.addEventListener("change", update);
  update();
  return el;
}

function kinds(orphans) {
  const byKind = Map.groupBy(orphans, (o) => o.kind || "database");
  const text = join([...byKind].map(([kind, list]) => (list.length === 1 ? `its ${kind}` : `its ${list.length} ${kind}s`))).join("");
  return [text[0].toUpperCase() + text.slice(1)];
}

function grace(o) {
  return o.expires && o.since ? Math.round((new Date(o.expires) - new Date(o.since)) / 3_600_000) : 24;
}

// removeMerged lets the developer choose which of items (from spare in
// worktrees.js) to remove; all are chosen to begin with. The list doesn't
// change while the dialog is open. It resolves true if any was removed.
export async function removeMerged(dash, items) {
  const boxes = items.map((x) => ({ x, box: h("input", { type: "checkbox", checked: true }) }));
  const chosen = () => boxes.filter(({ box }) => box.checked).map(({ x }) => x);
  let removed = 0;
  await ask({
    title: "Remove merged worktrees",
    body: [
      h("p", {}, "Their work is on the default branch and nothing is uncommitted. Barn deletes their folders and merged branches, and keeps their databases in Orphans for 24 hours."),
      h("ul", { class: "choices" }, boxes.map(({ x, box }) => h("li", {}, h("label", {}, box, h("span", {}, h("b", {}, nameOf(x)),
        h("small", {}, `${x.p.name}, ${x.w.opened ? `opened ${age(x.w.opened)} ago` : x.w.created ? `created ${age(x.w.created)} ago` : "never opened"}`)))))),
    ],
    cancel: "Keep them all",
    action: "Remove",
    busy: "Removing…",
    ready(yes) {
      const update = () => {
        const n = chosen().length;
        yes.firstChild.textContent = n ? `Remove ${count(n, "worktree")}` : "Remove";
        yes.disabled = n === 0;
      };
      boxes.forEach(({ box }) => box.addEventListener("change", update));
      update();
    },
    async run() {
      const list = chosen();
      const { results = [] } = await api.post("/v1/worktrees/remove", {
        worktrees: list.map(({ w }) => (w.merge.branch ? { dir: w.path, branch: w.merge.branch } : { dir: w.path })),
      });
      const skipped = list.map((x, i) => ({ x, result: results[i] })).filter(({ result }) => !result?.removed || result.error);
      removed = list.length - skipped.length;
      dash.report(results.flatMap((r) => r.warnings ?? []).join("\n"));
      if (skipped.length) {
        throw new Error([`Removed ${removed} of ${list.length}. Skipped:`,
          ...skipped.map(({ x, result }) => `${x.p.name} / ${nameOf(x)}: ${result?.error?.message ?? "Barn gave no reason"}`)].join("\n"));
      }
    },
  });
  return removed > 0;
}
