// The diffs in a Worktree's Changes tab: one changed file against HEAD, or
// one commit's patch (GET /v1/worktree/diff), read each time its <details>
// is opened.
import * as api from "./api.js";
import { h } from "./dom.js";
import { shell } from "./text.js";

// loadDiff fills details (see change in views/worktree.js).
export async function loadDiff(details) {
  const el = details.querySelector("[data-diff]");
  const { dir, path, commit } = details.dataset;
  if (!el.firstChild) {
    el.replaceChildren(h("p", { class: "muted" }, "Reading…"));
  }
  try {
    const res = await api.get("/v1/worktree/diff?" + new URLSearchParams(path ? { dir, path } : { dir, commit }));
    el.replaceChildren(...lines(res.diff ?? "", path ?? "this commit"));
    if (res.truncated) {
      el.append(h("p", { class: "muted" }, "The diff stops here, at 1 MiB. Run ",
        h("code", {}, path ? `git diff HEAD -- ${shell(path)}` : `git show ${commit.slice(0, 12)}`), " in the worktree for all of it."));
    }
  } catch (err) {
    el.replaceChildren(h("p", { class: "bad" }, err.message));
  }
}

function lines(diff, what) {
  if (diff.trim() === "") {
    return [h("p", { class: "muted" }, "No text changes.")];
  }
  // What comes before a file's first hunk is git's header, not a change.
  let inHunk = false;
  return [h("pre", { class: "diff", tabindex: "0", "aria-label": `Changes in ${what}` }, diff.replace(/\n$/, "").split("\n").map((line) => {
    if (line.startsWith("diff --")) {
      inHunk = false;
    } else if (line.startsWith("@@")) {
      inHunk = true;
    }
    const kind = !inHunk || line.startsWith("\\") ? "header" : { "@": "hunk", "+": "added", "-": "removed" }[line[0]];
    return h("span", { "data-line": kind }, line || " ");
  }))];
}
