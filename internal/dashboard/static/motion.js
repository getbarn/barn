// Whether the last thing the developer did was with the keyboard. What the
// keyboard opens or closes doesn't move (DESIGN.md, Motion), so panels and
// dialogs ask this as they open and close.
let keyboard = false;

for (const [event, value] of [["keydown", true], ["pointerdown", false]]) {
  document.addEventListener(event, () => (keyboard = value), { capture: true, passive: true });
}

export function byKeyboard() {
  return keyboard;
}

// onPhone is whether the page has its phone layout (style.css's breakpoint).
const phone = matchMedia("(max-width: 699px)");

export function onPhone() {
  return phone.matches;
}
