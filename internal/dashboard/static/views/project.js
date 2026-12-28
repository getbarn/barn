// The side panel of a Project: its warnings, folder, Default Branch, its
// Plugins' links and commands, how to add a Worktree, and Unlink.
import { h } from "../dom.js";
import { icon } from "../icons.js";
import { onPhone } from "../motion.js";
import { pluginBadges, pluginLinks } from "../pluginitems.js";
import { count, shell } from "../text.js";
import { nameOf, runs, warningsOf } from "../worktrees.js";
import { button, command, copyable, note, projectIcon } from "./parts.js";
import { commands } from "./worktree.js";

export function projectPanel(dash, p) {
  const phone = onPhone();
  const main = p.worktrees.find((w) => w.main);
  const recipe = dash.info(p.path, main.setup.state)?.recipe;
  const plugins = [...pluginBadges(p), ...pluginLinks(p)];
  const running = p.worktrees.filter(runs).length;
  return [
    h("header", { "data-k": "head" },
      phone ? h("button", { type: "button", class: "back", "data-act": "shut", "aria-label": "Back to worktrees" }, icon("caret")) : "",
      h("div", {}, h("h2", {}, p.name), h("p", {}, h("span", { class: "project" }, projectIcon(p), h("span", {}, "Project")))),
      phone ? "" : h("button", { type: "button", class: "icon-btn", "data-act": "shut", "aria-label": "Close (Escape)" }, icon("close"))),
    h("div", { class: "panel-body", "data-k": `project ${p.name}` },
      warnings(p),
      h("dl", { class: "facts" },
        recipe ? [h("dt", {}, "Stack"), h("dd", {}, recipe[0].toUpperCase() + recipe.slice(1))] : "",
        h("dt", {}, "Folder"), h("dd", {}, copyable(p.path, "folder")),
        h("dt", {}, "Default branch"), h("dd", { class: p.defaultBranch ? "mono" : false }, p.defaultBranch || "Not found"),
        h("dt", {}, "Worktrees"), h("dd", {}, `${p.worktrees.length}, ${running} running`),
        plugins.length ? [h("dt", {}, "Tools"), h("dd", {}, h("span", { class: "tools" }, plugins))] : ""),
      p.actions?.length ? [h("h3", {}, "Commands"), commands(dash, p.path, p.actions)] : "",
      h("h3", {}, "Add a worktree"),
      command(`cd ${shell(p.path)} && barn worktree add new-branch`),
      h("div", { class: "end" }, button("Unlink project", { act: "unlink", id: p.name, cls: "quiet", busy: dash.pending.has(`unlink:${p.name}`) && "Unlinking…" }))),
  ];
}

function warnings(p) {
  const { own, setup, envKeys } = warningsOf(p);
  const byFile = Map.groupBy(envKeys, (k) => `${nameOf({ p, w: k.w })}, ${k.file}`);
  return [
    own.map((text) => note("", h("p", {}, text))),
    setup.map(({ w, text }) => note(nameOf({ p, w }), h("p", {}, text))),
    envKeys.length ? note(`${count(envKeys.length, "env value")} still ${envKeys.length === 1 ? "names" : "name"} an old domain`,
      h("p", {}, "Barn doesn’t manage these keys, so change them to the worktree’s own address yourself."),
      [...byFile].map(([where, keys]) => h("p", {}, `${where}: `, h("span", { class: "mono" }, keys.map((k) => k.key).join(", "))))) : "",
  ];
}
