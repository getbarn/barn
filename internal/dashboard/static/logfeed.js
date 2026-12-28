// The live output of the Worktree on show, and why a Process failed.
//
// The view says whose output it wants with a <pre data-log="<Worktree path>"
// data-process="<name, or empty for all>"> (views/logs.js). After each
// render, follow keeps a stream open for the one on the page, and fills it.
import * as api from "./api.js";
import { h } from "./dom.js";
import { join, plain } from "./text.js";
import { inState, setupReason, statusOf, stepOf } from "./worktrees.js";

// maxLines is how much output the daemon keeps per Process
// (supervisor.RecentLines).
const maxLines = 1000;

const looksBad = /\w*(Error|Exception)\b(:| \[)|exit(ed)?( with)? status [1-9]|could not be|requires php|^(npm )?(error|fatal)\b/i;

let current = null; // { el, dir, process, stop } of the stream that is open

export function follow() {
  const el = document.querySelector("[data-log]");
  const { log: dir, process } = el?.dataset ?? {};
  if (current && current.el === el && current.dir === dir && current.process === process) {
    return;
  }
  current?.stop.abort();
  current = el ? { el, dir, process, stop: new AbortController() } : null;
  if (current) {
    run(current);
  }
}

async function run({ el, dir, process, stop: { signal } }) {
  const note = el.parentElement.querySelector("[data-log-note]");
  const query = new URLSearchParams(process ? { dir, process, follow: "true" } : { dir, follow: "true" });
  while (!signal.aborted) {
    // A reopened stream starts again from the output Barn kept.
    let fresh = true;
    let waiting = [];
    let timer = null;
    const flush = () => {
      timer = null;
      if (!signal.aborted) {
        show(el, waiting, fresh);
        waiting = [];
        fresh = false;
        note.textContent = "";
      }
    };
    note.textContent = el.firstChild ? "" : "No output yet. It shows here as the worktree runs.";
    let error = null;
    try {
      await api.stream("/v1/logs?" + query, (line) => {
        waiting.push(line);
        timer ??= setTimeout(flush, 30);
      }, signal);
    } catch (err) {
      error = err;
    }
    if (timer) {
      clearTimeout(timer);
      flush();
    }
    if (signal.aborted) {
      return;
    }
    if (error && !(error instanceof TypeError)) {
      note.textContent = error.message; // the daemon's answer: asking again won't help
      return;
    }
    // The daemon stopped or restarted, as a TypeError is a lost connection.
    await new Promise((resolve) => setTimeout(resolve, 2000));
  }
}

// show adds lines to el, in place of what it has if fresh. It stays at the
// newest line unless the developer scrolled up to read.
function show(el, lines, fresh) {
  const atEnd = fresh || el.scrollHeight - el.scrollTop - el.clientHeight < 8;
  const nodes = lines.slice(-maxLines).map((line) => {
    const text = plain(line.text);
    return h("span", { class: "line", "data-bad": looksBad.test(text), title: line.process },
      h("time", { datetime: line.time }, new Date(line.time).toTimeString().slice(0, 8)), h("i", {}, line.process), text || " ");
  });
  if (fresh) {
    el.replaceChildren(...nodes);
  } else {
    el.append(...nodes);
    while (el.childElementCount > maxLines) {
      el.firstElementChild.remove();
    }
  }
  if (atEnd) {
    el.scrollTop = el.scrollHeight;
  }
}

// shownText is the output on show as an agent would want it pasted.
export function shownText() {
  if (!current) {
    return "";
  }
  const lines = [...current.el.children].map((line) => `[${line.querySelector("i").textContent}] ${line.lastChild.textContent}`);
  return `Worktree: ${current.dir}\nLast output:\n${lines.join("\n")}`;
}

const reasons = new Map(); // Worktree path -> { process, line }, read once per failure

// reason is one line on why x is broken: the step or Process that failed,
// then the line of output that explains it. That line has to be read from
// the Process's output; changed is called when it arrives.
export function reason(x, changed) {
  const { w } = x;
  if (statusOf(w) === "failed") {
    const why = setupReason(w, plain);
    return `${stepOf(w).replace(/\s--?(\s|\w).*$/, "")} failed${why ? `: ${why}` : ""}`;
  }
  const failed = inState(w, "failed");
  const stopped = `${join(failed).join("")} stopped`;
  if (failed.length !== 1) {
    return stopped;
  }
  const [process] = failed;
  if (reasons.get(x.id)?.process !== process) {
    const entry = { process, line: "" };
    reasons.set(x.id, entry);
    api.stream("/v1/logs?" + new URLSearchParams({ dir: w.path, process }), ({ text }) => {
      const line = plain(text).trim();
      if (looksBad.test(line) && !/^exited/.test(line)) {
        entry.line = line;
      }
    }).then(() => entry.line && changed(), () => {}); // the name alone will do
  }
  const { line } = reasons.get(x.id);
  return line ? `${stopped}: ${line}` : stopped;
}

// forgetReasons drops what was read about Worktrees that no longer have a
// failed Process, so the next failure is read afresh.
export function forgetReasons(items) {
  const failing = new Set(items.filter((x) => statusOf(x.w) === "crashed").map((x) => x.id));
  for (const id of reasons.keys()) {
    if (!failing.has(id)) {
      reasons.delete(id);
    }
  }
}
