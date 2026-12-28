// What Plugins show on a Project, Worktree or Service: the links, badges and
// actions their manifests declare (the api.PluginItems fields of a Project,
// Worktree or Service). Plugins supply no UI of their own; this draws them.
// An action runs the Plugin's command (POST
// /v1/plugins/{plugin}/commands/{command}) and shows its result in a dialog.
import { post } from "./api.js";
import { show } from "./dialog.js";
import { h } from "./dom.js";
import { plain } from "./text.js";

// pluginLinks are the item's links, opening in a new tab.
export function pluginLinks(item) {
  return (item.links ?? []).map((l) =>
    h("a", { class: "link", href: href(l.url), target: "_blank", rel: "noopener", title: `From the ${l.plugin} plugin` }, l.label));
}

// pluginBadges are the item's badges.
export function pluginBadges(item) {
  return (item.badges ?? []).map((b) =>
    h("span", { class: "badge", title: b.title || `From the ${b.plugin} plugin` }, b.text));
}

// runAction runs the action a's command in the Worktree at dir and shows what
// it did.
export async function runAction(a, dir) {
  const res = await post(`/v1/plugins/${encodeURIComponent(a.plugin)}/commands/${encodeURIComponent(a.command)}`, { dir, args: a.args ?? [] });
  const effects = res.effects ?? [];
  const warnings = res.warnings ?? [];
  show({ title: a.label, body: [
    h("p", { class: "mono muted" }, `barn ${a.plugin} ${[a.command, ...(a.args ?? [])].join(" ")}`),
    effects.map((e) => h("pre", { class: "log", tabindex: "0" }, h("span", { class: "line" }, e.command ? `$ ${e.command.join(" ")}` : e.kind),
      e.output ? plain(e.output).replace(/\n$/, "").split("\n").map((line) => h("span", { class: "line" }, line || " ")) : "")),
    warnings.map((text) => h("p", {}, h("b", {}, "Warning: "), text)),
    res.error ? h("p", { class: "bad" }, res.error) : "",
    !res.error && !effects.length && !warnings.length ? "Done." : "",
  ] });
}

// href is url, keeping the port the Dashboard is served on for a URL under
// the Dashboard's Domain (such as Mailpit's Inbox at mail.<its Domain>),
// which the daemon serves on the same port.
export function href(url) {
  try {
    const u = new URL(url);
    if (location.port && (u.hostname === location.hostname || u.hostname.endsWith("." + location.hostname))) {
      u.port = location.port;
    }
    return u.href;
  } catch {
    return url;
  }
}
