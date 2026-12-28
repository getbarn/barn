// The Dashboard's modal dialogs: a title, a body and a row of buttons.
// Escape, or a click outside, closes one without doing anything. The browser
// gives the focus back to where it was.
import { h } from "./dom.js";
import { byKeyboard } from "./motion.js";

// modal shows a dialog. In body, strings become paragraphs and empty parts
// are left out; buttons go below it. canClose, if given, says whether it may
// be closed now.
export function modal({ title, body = [], buttons = [], wide = false, canClose = () => true }) {
  const dialog = h("dialog", { class: wide ? "dialog wide" : "dialog", "aria-labelledby": "dialog-title", "data-quick": byKeyboard() },
    h("h2", { id: "dialog-title" }, title),
    h("div", { class: "dialog-body" }, body.flat(Infinity).map((part) => (typeof part === "string" && part ? h("p", {}, part) : part))),
    h("div", { class: "dialog-buttons" }, buttons));
  dialog.addEventListener("cancel", (e) => !canClose() && e.preventDefault());
  let pressed = false; // whether the press began outside, so selecting text can't close it
  dialog.addEventListener("pointerdown", (e) => (pressed = e.target === dialog));
  dialog.addEventListener("click", (e) => pressed && e.target === dialog && canClose() && dialog.close());
  dialog.addEventListener("close", async () => {
    dialog.toggleAttribute("data-quick", byKeyboard());
    dialog.inert = true;
    await Promise.allSettled(dialog.getAnimations({ subtree: true }).map((a) => a.finished));
    dialog.remove();
  });
  document.body.append(dialog);
  dialog.showModal();
  return dialog;
}

function button(label, cls = "") {
  return h("button", { type: "button", class: `btn ${cls}`.trim() }, h("span", {}, label));
}

// ask asks before doing something that can't be undone, with a button named
// action. Cancel has the focus, so pressing Enter by habit destroys nothing.
//
// Choosing action runs run (an async function) with the dialog still open,
// its button saying busy. If run succeeds the dialog closes and ask resolves
// true. If it throws, the dialog shows the error and can only be closed, as
// what was confirmed may no longer be true, and ask resolves false.
//
// also ({ label, busy, run }) is a second, milder button; ask then resolves
// false. ready, called with the action's button, lets a body with choices
// keep the button's label and disabled state up to date.
export function ask({ title, body, action, busy, run, also, cancel = "Cancel", ready }) {
  return new Promise((resolve) => {
    let running = false;
    let result = false;
    const no = button(cancel);
    const yes = button(action, "danger");
    const other = also ? button(also.label) : null;
    const error = h("p", { class: "dialog-error", role: "alert", hidden: true });
    const dialog = modal({ title, body: [body, error], canClose: () => !running,
      buttons: [no, other ? h("span", { class: "actions" }, other, yes) : yes] });
    const choose = async (chosen, busyLabel, fn, outcome) => {
      const label = chosen.textContent;
      const inputs = [...dialog.querySelectorAll("button, input")];
      running = true;
      inputs.forEach((el) => (el.disabled = true));
      chosen.firstChild.textContent = busyLabel;
      try {
        await fn();
        result = outcome;
        running = false;
        dialog.close();
      } catch (err) {
        running = false;
        error.textContent = err.message;
        error.hidden = false;
        chosen.firstChild.textContent = label;
        no.firstChild.textContent = "Close";
        no.disabled = false;
        no.focus();
        error.scrollIntoView({ block: "nearest" });
      }
    };
    yes.addEventListener("click", () => choose(yes, busy, run, true));
    other?.addEventListener("click", () => choose(other, also.busy, also.run, false));
    no.addEventListener("click", () => dialog.close());
    dialog.addEventListener("close", () => resolve(result));
    ready?.(yes);
    no.focus();
  });
}

// show is a dialog with nothing to choose, only a Close button.
export function show({ title, body }) {
  const close = button("Close");
  const dialog = modal({ title, body, buttons: [close], wide: true });
  close.addEventListener("click", () => dialog.close());
  close.focus();
}
