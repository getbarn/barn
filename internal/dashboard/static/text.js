// Numbers, lists and times as the Dashboard writes them.

export function num(n) {
  return n.toLocaleString("en-US");
}

// count is "1 file" or "1,284 files".
export function count(n, one, many = one + "s") {
  return `${num(n)} ${n === 1 ? one : many}`;
}

// join puts items together as "a", "a and b" or "a, b and c", as children
// for h (items may be nodes).
export function join(items) {
  return items.flatMap((item, i) => [i === 0 ? "" : i === items.length - 1 ? " and " : ", ", item].flat());
}

// age is how long ago t (an ISO time) was, or how far off it is: "5m",
// "21h", "3d".
export function age(t) {
  const minutes = Math.abs(Date.now() - new Date(t)) / 60_000;
  if (minutes < 60) {
    return `${Math.max(1, Math.round(minutes))}m`;
  }
  return minutes < 48 * 60 ? `${Math.round(minutes / 60)}h` : `${Math.round(minutes / 1440)}d`;
}

// date is t in the browser's locale, for titles and details.
export function date(t) {
  return new Date(t).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

// initials is one or two letters for a name: the first of each of its first
// two words, so "docs-site" is "DS" and "atlas" is "A".
export function initials(name) {
  return name.split(/[-_.\s]+/).filter(Boolean).slice(0, 2).map((word) => [...word][0].toUpperCase()).join("");
}

// plain is a line of output without its terminal escape sequences (colours,
// cursor moves), which tools like Vite write even into a pipe.
export function plain(text) {
  return text.replace(/\x1b\[[0-9;?]*[ -\/]*[@-~]/g, "");
}

// shell quotes s for a POSIX shell if it needs it.
export function shell(s) {
  return /[^\w@%+=:,.\/-]/.test(s) ? `'${s.replace(/'/g, "'\\''")}'` : s;
}
