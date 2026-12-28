// What the Dashboard makes of the Worktrees in a ProjectList (the `projects`
// event). Pure functions of that data: no DOM, no requests.
//
// They work on items: { p, w, id }, a Worktree w of Project p, where id is
// the Worktree's path, which tells it apart from every other.

const day = 24 * 3_600_000;

// itemsOf lists every Worktree of projects, filling in the lists the API
// leaves out when they are empty.
export function itemsOf(projects) {
  return projects.flatMap((p) => p.worktrees.map((w) => {
    for (const list of ["declared", "processes", "aliases", "staleEnvKeys"]) {
      w[list] ??= [];
    }
    w.setup ??= { state: "ready" };
    if (w.merge) {
      w.merge.unmergedCommits ??= [];
      w.merge.changedFiles ??= [];
    }
    return { p, w, id: w.path };
  }));
}

// nameOf is what the Dashboard calls a Worktree: git's name for a linked
// one, and the branch it is on for the main one.
export function nameOf({ p, w }) {
  return w.main ? p.defaultBranch || p.name : w.name;
}

export const statusLabels = {
  failed: "Preparing failed",
  crashed: "Process failed",
  restarting: "Restarting",
  preparing: "Preparing",
  starting: "Starting",
  running: "Running",
  idle: "Idle",
  stopped: "Stopped",
};

// statusOf sums up how a Worktree is doing, worst first: preparing it
// failed, one of its Processes did ("crashed"), or its run state.
export function statusOf(w) {
  if (w.setup.state === "failed") {
    return "failed";
  }
  if (w.setup.state !== "ready") {
    return "preparing";
  }
  if (w.processes.some((pr) => pr.state === "failed")) {
    return "crashed";
  }
  if (w.processes.some((pr) => pr.state === "restarting")) {
    return "restarting";
  }
  return w.state || "stopped";
}

export function broken({ w }) {
  return ["failed", "crashed"].includes(statusOf(w));
}

export function runs(w) {
  return w.state === "running" || w.state === "starting";
}

// processesOf is the Worktree's declared Processes, the Primary Process
// first and the other HTTP ones next, then any running one its config no
// longer declares (every running one, if the config can't be read).
export function processesOf(w) {
  const rank = (d) => (d.primary ? 0 : d.http ? 1 : 2);
  const declared = [...w.declared].sort((a, b) => rank(a) - rank(b));
  return [...declared, ...w.processes.filter((pr) => !declared.some((d) => d.name === pr.name)).map((pr) => ({ name: pr.name }))];
}

// processStatus is how the Worktree's Process d (from processesOf) is doing,
// as a status with a glyph.
export function processStatus(w, d) {
  const state = w.processes.find((pr) => pr.name === d.name)?.state ?? "stopped";
  if (state === "running" && w.state === "starting") {
    return "starting";
  }
  if (state === "stopped" && w.state === "idle" && d.startMode === "lazy") {
    return "idle";
  }
  return state;
}

// inState names the Worktree's Processes in state.
export function inState(w, state) {
  return w.processes.filter((pr) => pr.state === state).map((pr) => pr.name);
}

// lastUsed is when a Worktree was last opened, or made if it never was.
export function lastUsed({ w }) {
  return +new Date(w.opened ?? w.created ?? 0);
}

export function byLastUsed(a, b) {
  return lastUsed(b) - lastUsed(a);
}

// newCommits are the Worktree's unmerged commits since it was last opened.
// A broken Worktree has none: it is in the list of failures already.
export function newCommits(x) {
  if (x.w.main || broken(x)) {
    return [];
  }
  const opened = x.w.opened ? +new Date(x.w.opened) : 0;
  return x.w.merge.unmergedCommits.filter((c) => +new Date(c.time) > opened);
}

// removable is whether nothing would be lost by Removing the Worktree: it is
// a linked one, merged, clean and not locked.
export function removable({ w }) {
  return !w.main && !w.merge.error && w.merge.merged && w.merge.clean && !w.merge.locked;
}

// spare lists the removable Worktrees nobody seems to be using: not running,
// not broken, and not opened or made in the last day.
export function spare(items) {
  return items.filter((x) => removable(x) && !runs(x.w) && !broken(x) && Date.now() - lastUsed(x) > day);
}

// pinned lists the pinned Worktrees, in the order they were pinned.
export function pinned(items) {
  return items.filter((x) => x.w.pinned).sort((a, b) => new Date(a.w.pinned) - new Date(b.w.pinned));
}

// search lists the Worktrees that have every word of query in their Project,
// name, branch or Domains: those whose name starts with it first, then those
// with it in their name, and the most recently used first among equals.
export function search(items, query) {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean);
  const text = ({ p, w }) => [p.name, nameOf({ p, w }), w.domain, w.primaryDomain, ...w.aliases, w.merge?.branch].join(" ").toLowerCase();
  const rank = (x) => {
    const at = nameOf(x).toLowerCase().indexOf(words[0]);
    return at === 0 ? 0 : at > 0 ? 1 : 2;
  };
  return items.filter((x) => words.every((word) => text(x).includes(word))).sort((a, b) => rank(a) - rank(b) || byLastUsed(a, b));
}

// stepOf is the preparing step a Worktree is at or failed at, as written in
// its config.
export function stepOf(w) {
  return (w.setup.step || "setup").replace(/^on_create: /, "");
}

// setupReason is the line that best says why preparing failed: an error the
// step printed, else what Barn reports.
export function setupReason(w, plain) {
  const out = (w.setup.output ?? []).map((line) => plain(line).trim()).filter(Boolean);
  return out.find((line) => /\w(Error|Exception):/.test(line)) ??
    out.find((line) => !/\bwarn/i.test(line) && /could not|cannot|not found|fatal|failed|error/i.test(line)) ??
    w.setup.error ?? out.at(-1);
}

// warningsOf are problems with a Project that aren't failures: its own
// (such as Plugins Barn couldn't fetch), those of preparing its Worktrees,
// and env keys that still name a Root Domain Barn no longer serves.
export function warningsOf(p) {
  const own = p.warnings ?? [];
  return {
    own,
    setup: p.worktrees.flatMap((w) => (w.setup.warnings ?? []).filter((text) => !own.includes(text)).map((text) => ({ w, text }))),
    envKeys: p.worktrees.flatMap((w) => w.staleEnvKeys.map((k) => ({ w, ...k }))),
  };
}

export function hasWarnings(p) {
  return Object.values(warningsOf(p)).some((list) => list.length > 0);
}
