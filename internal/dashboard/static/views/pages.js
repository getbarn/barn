// The pages about the machine rather than a Worktree: Services, Orphans,
// Plugins and Other devices. They are small links in the bar, as they are
// needed far less often than Home.
import { h } from "../dom.js";
import { icon } from "../icons.js";
import { pluginBadges, pluginLinks } from "../pluginitems.js";
import { age, count, date } from "../text.js";
import { logsPage } from "./logs.js";
import { button, command, copyable, pageTitle, status, table } from "./parts.js";

const lede = (...text) => h("p", { class: "lede" }, text);
const none = (...text) => h("p", { class: "muted none" }, text);

// services: starting and stopping a shared Service, its address and login,
// and what the Plugin that adds its Engine shows on it, such as Mailpit's
// Inbox. Stopping one keeps its data.
function services(dash) {
  const list = dash.services;
  return [pageTitle("Services"),
    lede("Shared by every project. Each starts by itself the first time something connects, and stopping one keeps its data."),
    !list ? "" : list.length === 0
      ? none("No services yet. Declare one in the ", h("code", {}, "[services]"), " table of ", h("code", {}, "barn.toml"), ", such as ", h("code", {}, 'redis = "7"'), ".")
      : table(["Service", "Address", "Login", "State", "Tools", ""], list.map((s) => {
        const up = s.state === "running";
        const label = up ? "Stop" : "Start";
        const busy = dash.pending.has(`service:${s.name}`) ? (up ? "Stopping…" : "Starting…") : s.state === "starting" ? "Starting…" : "";
        return { key: s.name, cells: [h("b", {}, s.name), copyable(`${s.host}:${s.port}`, `address of ${s.name}`),
          s.password ? copyable(s.user ? `${s.user} / ${s.password}` : s.password, `password of ${s.name}`, s.password) : h("span", { class: "muted nothing" }, "None"),
          [status(s.state), s.error ? h("p", { class: "bad" }, s.error) : ""],
          h("span", { class: "tools" }, pluginBadges(s), pluginLinks(s)),
          button(label, { act: "service", id: s.name, aria: `${label} ${s.name}`, busy })] };
      }))];
}

function orphans(dash) {
  const list = dash.orphans;
  const dropped = (o) => (!o.expires ? "No date set" : new Date(o.expires) < Date.now() ? "Any moment" : age(o.expires));
  return [pageTitle("Orphans", button("Drop all now", { act: "drop", id: "", busy: dash.pending.has("drop:") && "Looking…" })),
    lede("Databases and buckets of worktrees you removed and projects you unlinked. Barn keeps each for 24 hours, then drops it. Bring the worktree back before then and it gets them back."),
    !list ? "" : list.length === 0
      ? none("No orphans. When you remove a worktree, its database and bucket wait here for 24 hours.")
      : table(["Name", "Service", "What", "From", "Dropped in", ""], list.map((o) => {
        const id = `${o.service}/${o.database}`;
        return { key: id, cells: [h("span", { class: "mono" }, o.database), o.service, o.kind, `${o.project} / ${o.worktree || "main worktree"}`,
          h("span", { class: "num", title: o.expires ? date(o.expires) : false }, dropped(o)),
          button("Drop now", { act: "drop", id, aria: `Drop ${o.database} now`, busy: dash.pending.has(`drop:${id}`) && "Dropping…" })] };
      }))];
}

// plugins: what is installed, and the update `barn plugin update` would
// install. Updating stays in the terminal, where the developer confirms what
// a new version may do.
function plugins(dash) {
  const list = dash.plugins;
  const updates = (list ?? []).filter((p) => p.update).length;
  return [pageTitle("Plugins"),
    lede("What Barn knows about stacks, tools and services. It fetches the ones a project needs from the signed catalog when you link it."),
    updates ? [h("p", {}, `${count(updates, "update")} available. This shows what each may do before it installs anything:`), command("barn plugin update")] : "",
    !list ? "" : list.length === 0
      ? none("No plugins yet. Barn fetches them when you link a project, or add one with ", h("code", {}, "barn plugin add"), ".")
      : table(["Plugin", "Version", "Source", "Update"], list.map((p) => ({ key: p.name, cells: [
        [h("b", {}, p.name), p.global ? h("span", { class: "muted" }, " machine-wide") : ""], h("span", { class: "num" }, p.version), p.source,
        p.update ? h("span", { class: "num", title: `SHA-256 ${p.update.sha256}` }, `${p.update.from} → ${p.update.to}`) : h("span", { class: "muted" }, "Up to date")] })))];
}

// devices: how other devices reach Barn. Its address list is loopback and
// what the personal config's `listen` names, each with whether it works.
function devices(dash) {
  const info = dash.daemon;
  if (!info) {
    return [pageTitle("Other devices")];
  }
  const local = info.rootDomain === "localhost";
  const address = (name, detail, state, label, error) => h("li", { "data-k": name }, h("span", { class: "mono" }, name),
    detail ? h("span", { class: "muted" }, detail) : "", status(state, label), error ? h("p", { class: state === "failed" ? "bad" : "muted" }, error) : "");
  return [pageTitle("Other devices"),
    local
      ? [lede("Only this computer can open your worktrees, because they are under ", h("b", {}, "localhost"), ". To open them on your phone, set a domain you own."), command("barn root-domain set dev.example.com")]
      : [lede("Your worktrees are under ", h("b", {}, info.rootDomain), ", so any device that can reach these addresses opens them at the same URLs."),
        h("section", { class: "qr" }, h("img", { src: "/ca/qr.svg", alt: `QR code for ${info.caPage}`, width: 148, height: 148 }),
          h("div", {}, h("h2", {}, "Trust Barn on your phone"), h("p", {}, "Scan this once per device. The page installs Barn’s certificate, so HTTPS works without warnings."),
            h("p", {}, h("a", { class: "link mono", href: info.caPage, target: "_blank", rel: "noopener" }, info.caPage))))],
    h("h2", {}, "Addresses"),
    info.listenError ? h("p", { class: "bad" }, `Barn can’t read listen from your config: ${info.listenError}`) : "",
    h("ul", { class: "list addresses" }, address(info.proxyAddr.replace(/:\d+$/, ""), "This computer only", "running", "Listening"),
      (info.listen ?? []).map((a) => address(a.name, a.ip && a.ip !== a.name ? a.ip : "", a.listening ? "running" : "failed", a.listening ? "Listening" : "Not listening", a.error)))];
}

function notFound() {
  return [pageTitle("There’s no page here"), h("p", { class: "lede" }, h("a", { class: "link", href: "/" }, "Go to your worktrees"))];
}

// pages are the pages besides Home, by route.page.
export const pages = {
  logs: { title: "Logs", view: logsPage, wide: true },
  services: { title: "Services", view: services },
  orphans: { title: "Orphans", view: orphans },
  plugins: { title: "Plugins", view: plugins },
  devices: { title: "Other devices", view: devices },
  "not-found": { title: "Not found", view: notFound },
};

export function toHome() {
  return h("a", { class: "link to-home", href: "/" }, icon("caret"), "Worktrees");
}
