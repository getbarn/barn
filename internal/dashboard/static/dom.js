// h builds an element: h("a", { href: "/" }, "text", child…). Strings become
// text nodes (never HTML), so names from repositories can't inject markup.
// Attributes set to false, null or undefined are left out; true sets an empty
// attribute. Children may be nested arrays; "", null, undefined and false are
// left out, so a child can be a condition.
export function h(tag, attrs = {}, ...children) {
  return fill(document.createElement(tag), attrs, children);
}

const svgNS = "http://www.w3.org/2000/svg";

// svg is h for an SVG element.
export function svg(tag, attrs = {}, ...children) {
  return fill(document.createElementNS(svgNS, tag), attrs, children);
}

function fill(el, attrs, children) {
  for (const [name, value] of Object.entries(attrs)) {
    if (value === false || value === null || value === undefined) {
      continue;
    }
    el.setAttribute(name, value === true ? "" : String(value));
  }
  for (const child of children.flat(Infinity)) {
    if (child === "" || child === null || child === undefined || child === false) {
      continue;
    }
    el.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return el;
}

// patch makes el's children what nodes are, changing the elements already
// there instead of replacing them. So a live update leaves the focus, the
// scroll position, a text selection and a running transition alone.
//
// Siblings are matched by their data-k, or by place and tag without one: give
// data-k to whatever can come, go or move. Three things belong to the page
// and not to the nodes, so patch leaves them: an element's style, whether a
// <details> is open, and the children of an element with data-own, which the
// code that made it fills in.
export function patch(el, nodes) {
  const next = nodes.flat(Infinity).filter((n) => n instanceof Node);
  const keyed = new Map();
  for (const child of el.children) {
    if (child.dataset.k) {
      keyed.set(child.dataset.k, child);
    }
  }
  const staying = new Set(next.map((n) => n.dataset?.k).filter(Boolean));
  let at = el.firstChild;
  for (const node of next) {
    const key = node.dataset?.k;
    let match = null;
    if (key) {
      match = keyed.get(key) ?? null;
    } else if (at && !at.dataset?.k && at.nodeType === node.nodeType && at.nodeName === node.nodeName) {
      match = at;
    }
    if (!match) {
      el.insertBefore(node, at);
      continue;
    }
    // Drop what is leaving rather than move what stays: an element that is
    // moved loses the focus.
    while (key && at && at !== match && at.dataset?.k && !staying.has(at.dataset.k)) {
      const gone = at;
      at = at.nextSibling;
      gone.remove();
    }
    if (match === at) {
      at = at.nextSibling;
    } else {
      el.insertBefore(match, at);
    }
    update(match, node);
  }
  while (at) {
    const gone = at;
    at = at.nextSibling;
    gone.remove();
  }
}

const kept = new Set(["style", "open", "data-copied"]);

function update(el, node) {
  if (el.nodeType !== Node.ELEMENT_NODE) {
    if (el.nodeValue !== node.nodeValue) {
      el.nodeValue = node.nodeValue;
    }
    return;
  }
  for (const { name } of [...el.attributes]) {
    if (!node.hasAttribute(name) && !kept.has(name)) {
      el.removeAttribute(name);
    }
  }
  for (const { name, value } of node.attributes) {
    if (el.getAttribute(name) !== value) {
      el.setAttribute(name, value);
    }
  }
  if (el.nodeName !== "INPUT" && !node.hasAttribute("data-own")) {
    patch(el, [...node.childNodes]);
  }
}
