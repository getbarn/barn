// The Dashboard's URLs. The daemon answers every one of them with
// index.html, so reloading a page or opening a bookmark shows it again.
//
//   /                                  Home
//   /projects/<name>                   Home, with the Project's panel open
//   /projects/<name>?worktree=<name>&tab=<tab>[&process=<name>]
//                                      Home, with a Worktree's panel open
//                                      (worktree= names the main one)
//   /logs?dir=<path>[&process=<name>]  a Worktree's output, full page
//   /services /orphans /plugins /devices

const pages = ["logs", "services", "orphans", "plugins", "devices"];

// parse returns the route url names: { page, project, worktree, tab, dir,
// process }. page is "home" for Home with or without a panel, and
// "not-found" for a path that names nothing. worktree is null for a Project's
// own panel and "" for its main Worktree.
export function parse(url) {
  const { searchParams: q } = url;
  const route = { page: "not-found", project: null, worktree: null, tab: q.get("tab") ?? "", dir: q.get("dir") ?? "", process: q.get("process") ?? "" };
  const path = url.pathname.split("/").filter(Boolean);
  if (path.length === 0) {
    route.page = "home";
  } else if (path.length === 1 && pages.includes(path[0])) {
    route.page = path[0];
  } else if (path.length === 2 && path[0] === "projects") {
    try {
      route.project = decodeURIComponent(path[1]);
      route.worktree = q.get("worktree");
      route.page = "home";
    } catch {
      // Not a name: there is no such page.
    }
  }
  return route;
}

export function projectHref(p) {
  return `/projects/${encodeURIComponent(p.name)}`;
}

// panelHref is Home with Worktree x's panel open on tab, or, without tab, on
// the one that suits its state.
export function panelHref({ p, w }, tab, process) {
  const q = new URLSearchParams({ worktree: w.name ?? "" });
  if (tab) {
    q.set("tab", tab);
  }
  if (process) {
    q.set("process", process);
  }
  return `${projectHref(p)}?${q}`;
}

// logsHref is the Logs page for the Worktree at dir: all its Processes, or
// just process.
export function logsHref(dir, process) {
  return "/logs?" + new URLSearchParams(process ? { dir, process } : { dir });
}

// ownLink is the URL of the link that click e follows to one of the
// Dashboard's own pages, or null for what the browser should do itself:
// links to other sites, new tabs, downloads and modified clicks.
export function ownLink(e) {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) {
    return null;
  }
  const a = e.target.closest?.("a[href]");
  if (!a || (a.target && a.target !== "_self") || a.hasAttribute("download") || a.origin !== location.origin || /^\/(api|ca)(\/|$)/.test(a.pathname)) {
    return null;
  }
  return a.href;
}
