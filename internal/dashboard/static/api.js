// The daemon's JSON API, mounted under /api: the same routes the CLI uses
// (package api). Every function throws an Error with the API's message, and
// its code (such as "worktree_changed") as err.code.

export async function get(path) {
  return parse(await fetch("/api" + path, { headers: { Accept: "application/json" } }));
}

export async function del(path) {
  return parse(await fetch("/api" + path, { method: "DELETE", headers: { Accept: "application/json" } }));
}

export async function post(path, body = {}) {
  return parse(await fetch("/api" + path, {
    method: "POST",
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: JSON.stringify(body),
  }));
}

// stream reads an NDJSON route such as /v1/logs, calling onLine with each
// line parsed, until it ends or signal aborts.
export async function stream(path, onLine, signal) {
  const res = await fetch("/api" + path, { signal });
  if (!res.ok) {
    await parse(res);
  }
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let rest = "";
  for (;;) {
    const { value, done } = await reader.read();
    if (done) {
      return;
    }
    const lines = (rest + value).split("\n");
    rest = lines.pop();
    for (const line of lines) {
      if (line.trim() !== "") {
        onLine(JSON.parse(line));
      }
    }
  }
}

async function parse(res) {
  const body = await res.json().catch(() => null);
  if (!res.ok) {
    throw Object.assign(new Error(body?.error?.message ?? `${res.status} ${res.statusText}`), { code: body?.error?.code ?? "" });
  }
  return body;
}
