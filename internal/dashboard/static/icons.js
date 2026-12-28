// The Dashboard's icons, drawn as inline SVG since the Dashboard is served
// offline and its Content-Security-Policy allows no other sources. They are
// hidden from screen readers: the text or label next to one says what it is.
import { svg } from "./dom.js";

const path = (d, attrs = {}) => ["path", { d, ...attrs }];
const solid = { fill: "currentColor" };

const shapes = {
  start: [path("M5.5 3.2v9.6l7.2-4.8z", solid)],
  stop: [["rect", { x: 4, y: 4, width: 8, height: 8, rx: 1, ...solid }]],
  open: [path("M6 3.5H3.5v9h9V10M9 3.5h3.5V7M12.2 3.8 7.5 8.5")],
  copy: [["rect", { x: 5.5, y: 5.5, width: 7.5, height: 7.5, rx: 1.2 }], path("M10.5 3H4.2C3.5 3 3 3.5 3 4.2v6.3")],
  check: [path("m3.5 8.5 3 3 6-7")],
  remove: [path("M3 4.5h10M6.5 4.5V3h3v1.5M4.5 4.5l.6 8.5h5.8l.6-8.5")],
  search: [["circle", { cx: 7, cy: 7, r: 4 }], path("m10 10 3 3")],
  close: [path("m4 4 8 8M12 4l-8 8")],
  caret: [path("m6 4 4 4-4 4")],
  menu: [path("M2.5 4.5h11M2.5 8h11M2.5 11.5h11")],
  warning: [["circle", { cx: 8, cy: 8, r: 5.8 }], path("M8 4.8v3.7M8 10.7v.4")],
  pin: [path("M5.5 2.2h5l-.6 4.3 2.1 2.5H4l2.1-2.5z", { class: "pin-head" }), path("M8 9v4.8")],
};

// icon returns the named icon.
export function icon(name) {
  return svg("svg", { class: "icon", width: 16, height: 16, viewBox: "0 0 16 16", "aria-hidden": "true" },
    shapes[name].map(([tag, attrs]) => svg(tag, attrs)));
}

const dashed = [["circle", { cx: 6, cy: 6, r: 4, "stroke-dasharray": "4 2.3" }]];
const triangle = [path("M6 1.2 11.2 10.6H.8z", solid)];

// A status has its own shape as well as its own colour, so it can be told
// apart without seeing colour.
const statuses = {
  running: [["circle", { cx: 6, cy: 6, r: 4.5, ...solid }]],
  starting: dashed,
  restarting: dashed,
  preparing: dashed,
  idle: [path("M9.8 7.6A4.4 4.4 0 1 1 4.6 2.2a3.6 3.6 0 0 0 5.2 5.4z", { ...solid, stroke: "none" })],
  stopped: [["circle", { cx: 6, cy: 6, r: 3.8 }]],
  failed: triangle,
  crashed: triangle,
};

// glyph is the shape of a status (see statusOf in worktrees.js).
export function glyph(status) {
  return svg("svg", { class: "glyph", width: 12, height: 12, viewBox: "0 0 12 12", "aria-hidden": "true" },
    statuses[status].map(([tag, attrs]) => svg(tag, attrs)));
}

// mark is Barn's logo.
export function mark() {
  return svg("svg", { class: "mark", width: 30, height: 30, viewBox: "0 0 48 48", "aria-hidden": "true" },
    svg("path", { d: "M14 4v40M14 20h12q10 0 10 10t-10 10H14" }),
    svg("circle", { cx: 36, cy: 30, r: 8.5 }), svg("circle", { cx: 36, cy: 30, r: 4 }));
}
