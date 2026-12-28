// The side panel's frame: opening and closing it, and its width. What is in
// it comes from views/worktree.js and views/project.js.
//
// It slides over the page, which never moves or resizes for it. While it is
// open the page behind is dimmed and inert, so a click outside the panel only
// closes it (DESIGN.md, Interaction).
import { patch } from "./dom.js";
import { byKeyboard } from "./motion.js";

const min = 400;
const usual = 620;
const pageLeft = 120; // how much of the page always stays in view
const storageKey = "barn-panel-width";

const panel = document.getElementById("panel");
const content = panel.querySelector(".panel-content");
const handle = panel.querySelector(".resize");
const page = document.getElementById("app");

let wanted = usual;
let shown = null; // what the panel is open on, or null

// mountPanel sets the panel up; close is called when a click outside asks to
// close it.
export function mountPanel(close) {
  try {
    wanted = Number(localStorage.getItem(storageKey)) || usual;
  } catch {
    // Storage is turned off: the usual width will do.
  }
  resize(wanted);
  window.addEventListener("resize", () => resize(wanted));

  // The dim covers all that isn't the panel. A click is a press and a release
  // on it, so letting go of a resize or a text selection out there isn't one.
  document.getElementById("dim").addEventListener("click", close);

  handle.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) {
      return;
    }
    e.preventDefault();
    handle.setPointerCapture(e.pointerId);
    const offset = e.clientX - (window.innerWidth - width());
    const done = new AbortController();
    panel.toggleAttribute("data-resizing", true);
    handle.addEventListener("pointermove", (m) => resize(window.innerWidth - m.clientX + offset), { signal: done.signal });
    for (const end of ["pointerup", "pointercancel"]) {
      handle.addEventListener(end, () => {
        done.abort();
        panel.removeAttribute("data-resizing");
        save(width());
      }, { signal: done.signal });
    }
  });
  handle.addEventListener("dblclick", () => save(usual));
  handle.addEventListener("keydown", (e) => {
    const to = { ArrowLeft: width() + 40, ArrowRight: width() - 40, Home: min, End: max(), Enter: usual }[e.key];
    if (to) {
      e.preventDefault();
      save(to);
    }
  });
}

function max() {
  return Math.max(min, window.innerWidth - pageLeft);
}

function width() {
  return Math.round(Math.min(max(), Math.max(min, wanted)));
}

function resize(to) {
  wanted = to;
  panel.style.setProperty("--panel-width", `${width()}px`);
  handle.setAttribute("aria-valuemin", min);
  handle.setAttribute("aria-valuemax", max());
  handle.setAttribute("aria-valuenow", width());
}

function save(to) {
  resize(to);
  wanted = width();
  try {
    localStorage.setItem(storageKey, wanted);
  } catch {
    // Storage is turned off: the width lasts as long as the page.
  }
}

// showPanel opens the panel on key (what it is about) named label, or updates
// it if it is open on that already. quick opens it without motion, as the
// keyboard does.
export function showPanel(key, label, nodes, quick) {
  const opening = shown === null;
  const other = shown !== key;
  shown = key;
  patch(content, nodes);
  panel.setAttribute("aria-label", label);
  if (opening) {
    still(quick || byKeyboard());
    panel.inert = false;
    panel.toggleAttribute("data-open", true);
    page.inert = true;
  }
  if (other) {
    // On a phone the panel is a page of its own, so start at its way back.
    const back = content.querySelector(".back");
    (back ?? panel).focus({ preventScroll: true });
  }
}

// hidePanel closes the panel. Its content stays while it slides out.
export function hidePanel(quick) {
  if (shown === null) {
    return;
  }
  shown = null;
  still(quick || byKeyboard());
  panel.removeAttribute("data-open");
  panel.inert = true;
  page.inert = false;
  // Nothing in a closed panel should be followed or found by the page.
  content.querySelectorAll("[data-log]").forEach((el) => el.removeAttribute("data-log"));
}

export function panelOpen() {
  return shown !== null;
}

function still(on) {
  document.body.toggleAttribute("data-still", on);
}
