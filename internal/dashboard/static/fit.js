// Names too long for their place. Agents' branch names often differ only at
// the end, so a name loses its middle and never its end (DESIGN.md,
// Typography); hovering shows it whole.

// fitNames shortens the [data-fit] elements that overflow the lines their
// style allows. A render puts the whole name back, so this runs after each.
export function fitNames() {
  const long = [...document.querySelectorAll("[data-fit]")].filter(overflows);
  for (const el of long) {
    const name = [...el.textContent];
    const owner = el.closest("a, button") ?? el;
    owner.title = el.textContent;
    owner.setAttribute("aria-label", el.textContent);
    let low = 4;
    let high = name.length - 1;
    while (low < high) {
      const middle = Math.ceil((low + high) / 2);
      el.textContent = cut(name, middle);
      if (overflows(el)) {
        high = middle - 1;
      } else {
        low = middle;
      }
    }
    el.textContent = cut(name, low);
  }
}

function overflows(el) {
  return el.scrollHeight > el.clientHeight + 2;
}

function cut(name, length) {
  const end = Math.ceil(length * 0.45);
  return name.slice(0, length - end).join("") + "…" + name.slice(-end).join("");
}
