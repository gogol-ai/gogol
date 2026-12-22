// parseRoute reads a fragment of this console ("#run/ID/logs/T/N/stdout",
// "#runs?status=failed", "#group/ID") into a page. The fragment is split first and each
// part decoded on its own: an encoded "/" or "?" stays inside its part, and
// a malformed escape gives {page: "bad"} instead of an exception.
"use strict";

function parseRoute(hash) {
  const h = String(hash).replace(/^#/, "");
  const q = h.indexOf("?");
  const rawPath = q < 0 ? h : h.slice(0, q);
  const rawQuery = q < 0 ? "" : h.slice(q + 1);
  let parts;
  try {
    parts = rawPath.split("/").filter((p) => p !== "").map(decodeURIComponent);
  } catch (_) {
    return { page: "bad" };
  }
  if (parts[0] === "run" && parts[1]) {
    const run = parts[1];
    if (parts.length === 3 && parts[2] === "report") return { page: "report", run };
    if (parts[2] === "logs" && parts.length >= 6) {
      return { page: "log", run, task: parts[3], attempt: parts[4], stream: parts.slice(5) };
    }
    if (parts.length === 2) return { page: "run", run };
    return { page: "bad" };
  }
  if (parts.length === 1 && parts[0] === "groups") return { page: "groups" };
  if (parts[0] === "group" && parts.length === 2) return { page: "group", group: parts[1] };
  if (parts.length === 0 || (parts.length === 1 && parts[0] === "runs")) {
    // URLSearchParams decodes on its own and never throws.
    return { page: "runs", status: new URLSearchParams(rawQuery).get("status") || "" };
  }
  return { page: "bad" };
}
