// Decisions from the console. A decision is sent with the
// journal head of the state the page showed and one idempotency key per
// confirmation; the server hands it to gogol resume, which refuses it if
// the run changed since. Nothing here resends a decision on its own: after
// a refusal or an unknown outcome the page shows the run as it is now and
// the person decides again. Everything is put on the page as text.
"use strict";

const ACTION_LABEL = { approve: "Approve", reject: "Reject", retry: "Retry", fail: "Fail", "assumption-decisions": "Decide assumptions" };
const OP_EVERY = 1000;
// Following an operation stops after this many failed requests in a row;
// asking again resumes it.
const OP_GIVE_UP = 30;

// resumeWords are the arguments of the gogol resume that takes decision d
// (the request body) on run runID, as the console shows them.
function resumeWords(runID, d) {
  const w = ["resume", runID];
  for (const k of ["retry", "fail", "approve", "reject"]) {
    for (const id of d[k] || []) w.push("--" + k, id);
  }
  for (const id of d.accept_changes || []) w.push("--accept-changes", id);
  for (const a of d.assumption_decisions || []) w.push("--assumption-decisions", "decisions-" + a.task + ".yaml");
  if (d.reason) w.push("--reason", d.reason);
  w.push("--expect-head", d.expected_journal_head);
  return w;
}

// decisionsYAML is the --assumption-decisions file of a, as the console
// shows it next to the command. Strings are JSON-quoted, which YAML reads.
function decisionsYAML(a) {
  const lines = ["task: " + a.task, "attempt: " + a.attempt, "decisions:"];
  for (const d of a.decisions) {
    lines.push("  - id: " + d.id, "    decision: " + d.decision);
    if (d.decision === "reject") lines.push("    answer: " + JSON.stringify(d.answer));
  }
  return lines.join("\n") + "\n";
}

// decisionCommands are the commands that take each action of a waiting
// task in a terminal, on the state shown.
function decisionCommands(s, t) {
  const head = s.journal.head;
  return t.decision.actions.map((action) => {
    if (action === "assumption-decisions") {
      return cmdLine(command("resume", s.run_id, "--assumption-decisions", "DECISIONS.yaml", "--reason", "REASON", "--expect-head", head));
    }
    const reason = action === "approve" || action === "reject" ? ["--reason", "REASON"] : [];
    return cmdLine(command("resume", s.run_id, "--" + action, t.id, ...reason, "--expect-head", head));
  });
}

// decisionControls are the buttons of a waiting task's actions. ctl is the
// run page's: begin() when a decision is being written (the live status
// must not replace it), end() when it is done or dropped.
function decisionControls(s, t, ctl) {
  const box = el("div", { class: "actions" });
  const buttons = el("div", { class: "bar" });
  for (const action of t.decision.actions) {
    buttons.append(el("button", { type: "button", onclick: () => {
      ctl.begin();
      box.replaceChildren(decisionPanel(s, t, action, () => {
        box.replaceChildren(buttons, terminal);
        ctl.end();
      }, ctl));
    } }, (ACTION_LABEL[action] || action) + "…"));
  }
  const terminal = el("details", {}, el("summary", { class: "muted" }, "or in a terminal"), decisionCommands(s, t));
  box.append(buttons, terminal);
  return box;
}

// decisionPanel asks for what the action needs, shows the command it
// stands for, and sends it once confirmed.
function decisionPanel(s, t, action, cancel, ctl) {
  const head = s.journal.head; // the state shown: what the decision is taken on
  const fields = el("div", { class: "fields" });
  const reason = el("textarea", { rows: "2", maxlength: "4096", placeholder: "Why (recorded with the decision)" });
  let accept = null;
  const choices = [];
  if (action === "approve") {
    accept = el("input", { type: "checkbox" });
    fields.append(el("label", {}, accept, " accept changes to the tree since its evidence was given (needs a reason)"));
  }
  if (action === "assumption-decisions") {
    for (const as of t.decision.assumptions || []) {
      const pick = el("select", {}, el("option", { value: "accept" }, "accept"), el("option", { value: "reject" }, "reject"));
      const answer = el("textarea", { rows: "2", maxlength: "2000", placeholder: "What the agent is to do instead", hidden: "" });
      pick.addEventListener("change", () => { answer.hidden = pick.value !== "reject"; update(); });
      answer.addEventListener("input", update);
      choices.push({ id: as.id, pick, answer });
      fields.append(el("div", { class: "assumption" },
        el("div", {}, el("span", { class: "mono" }, as.id), " (" + as.source + "): " + as.decision),
        el("div", { class: "muted" }, as.reason, as.impact ? " · impact: " + as.impact : ""),
        pick, answer));
    }
  }
  fields.append(el("label", { class: "block" }, "Reason", reason));
  const preview = el("div", {});
  const out = el("div", {});
  const sendBtn = el("button", { type: "button", class: "primary" }, "Send");
  const cancelBtn = el("button", { type: "button", onclick: cancel }, "Cancel");
  let key = null; // one per confirmation, kept to ask again after a lost answer
  let opID = ""; // the operation, once an answer named it
  let sent = 0; // requests sent with this key

  function body() {
    const d = { expected_journal_head: head };
    if (action === "assumption-decisions") {
      d.assumption_decisions = [{
        task: t.id, attempt: t.last_attempt ? t.last_attempt.number : 1,
        decisions: choices.map((c) => c.pick.value === "reject"
          ? { id: c.id, decision: "reject", answer: c.answer.value.trim() }
          : { id: c.id, decision: "accept" }),
      }];
    } else {
      d[action] = [t.id];
      if (accept && accept.checked) d.accept_changes = [t.id];
    }
    if (reason.value.trim()) d.reason = reason.value.trim();
    return d;
  }
  function problem(d) {
    if (d.accept_changes && !d.reason) return "Accepting changes needs a reason.";
    for (const a of d.assumption_decisions || []) {
      for (const x of a.decisions) if (x.decision === "reject" && !x.answer) return "A rejected assumption needs an answer: " + x.id + ".";
    }
    return "";
  }
  function update() {
    const d = body();
    const parts = [el("div", { class: "muted" }, "This runs:"), cmdLine(command(...resumeWords(s.run_id, d)))];
    for (const a of d.assumption_decisions || []) {
      parts.push(el("div", { class: "muted" }, "with decisions-" + a.task + ".yaml:"), el("pre", { class: "yaml" }, decisionsYAML(a)));
    }
    const p = problem(d);
    if (p) parts.push(el("p", { class: "muted" }, p));
    sendBtn.disabled = !!p;
    preview.replaceChildren(...parts);
  }
  reason.addEventListener("input", update);
  if (accept) accept.addEventListener("change", update);

  sendBtn.addEventListener("click", async () => {
    const d = body();
    if (problem(d)) return;
    key = key || crypto.randomUUID();
    for (const n of fields.querySelectorAll("textarea, select, input")) n.disabled = true;
    sendBtn.disabled = true;
    cancelBtn.disabled = true;
    sendBtn.textContent = "Sending…";
    out.replaceChildren(el("p", { class: "muted" }, "Handing the decision to gogol resume…"));
    const settle = (msgNode, ok) => {
      // Done with this decision: the outcome stays on the page, and the
      // run is shown as it is now.
      ctl.outcome(msgNode, ok);
      ctl.end(true);
    };
    // Nothing is known about this decision until a whole answer is read:
    // the same key is kept, and asking again starts nothing a second time.
    const lost = (detail) => {
      out.replaceChildren(el("div", { class: "notice error" },
        el("p", {}, "No complete answer from the server" + (opID ? " about operation " + opID : "") +
          ": the decision may or may not have been taken. Asking again sends the same request with the same key: it is never taken twice, and the answer says what became of it."),
        detail || null));
      sendBtn.textContent = "Ask again";
      sendBtn.disabled = false;
      cancelBtn.disabled = false;
    };
    sent++;
    let ans;
    try {
      ans = await sendDecision(s.run_id, key, d, ctl.signal);
    } catch (e) {
      if (!ctl.signal.aborted) lost(null);
      return;
    }
    const v = ans.body;
    if (!v.operation) {
      if (ans.status >= 400 && ans.status < 500 && v.error) {
        // Refused before anything was started for this request.
        settle(notSent(ans, sent > 1), false);
      } else {
        lost(null);
      }
      return;
    }
    opID = v.operation;
    if (v.decision_state === "pending") {
      out.replaceChildren(el("p", { class: "muted" }, "gogol resume is still working (operation " + opID + "); following it…"));
      ans = await followOperation(opID, ctl.signal, (n, failed) => out.replaceChildren(el("p", { class: "muted" },
        "Still waiting for gogol resume (" + n + " s)" + (failed ? "; the server did not answer the last " + failed + " time(s)" : "") + "…")));
      if (!ans) return; // left the page
      if (ans.lost) {
        lost(errorNotice(ans.lost));
        return;
      }
    }
    settle(...outcomeText(ans));
  });
  update();
  return el("div", { class: "panel" }, el("strong", {}, ACTION_LABEL[action] + " " + t.id), fields, preview, el("div", { class: "bar" }, sendBtn, cancelBtn), out);
}

// sendDecision posts the decision and returns the status and the JSON
// answer, whatever the status. It throws when no whole answer was read
// (no connection, a cut or unreadable body): the decision may then have
// been taken.
async function sendDecision(runID, key, d, signal) {
  const resp = await fetch("/api/v1/runs/" + encodeURIComponent(runID) + "/resume", {
    method: "POST",
    headers: {
      Authorization: "Bearer " + sessionStorage.getItem(TOKEN_KEY),
      "Content-Type": "application/json",
      "Idempotency-Key": key,
    },
    body: JSON.stringify(d),
    cache: "no-store",
    credentials: "omit",
    signal,
  });
  const body = await resp.json();
  if (!body || typeof body !== "object") throw new Error("unreadable answer");
  return { status: resp.status, body };
}

// followOperation asks for the operation until its decision is no longer
// pending, and answers as the resume endpoint would have. It returns null
// when the page was left, and {lost} when it gave up: the token is no
// longer accepted (a restarted server), the operation is not there, or
// the server did not answer OP_GIVE_UP times in a row.
async function followOperation(op, signal, tick) {
  let failed = 0;
  for (let n = 1; ; n++) {
    try {
      await new Promise((resolve, reject) => {
        const t = setTimeout(resolve, OP_EVERY);
        signal.addEventListener("abort", () => { clearTimeout(t); reject(signal.reason); }, { once: true });
      });
    } catch (_) {
      return null;
    }
    tick(n, failed);
    let v;
    try {
      const one = AbortSignal.any([signal, AbortSignal.timeout(10 * OP_EVERY)]);
      v = await (await api("/operations/" + encodeURIComponent(op), { signal: one })).json();
    } catch (e) {
      if (signal.aborted) return null;
      if (e instanceof APIError && e.status >= 400 && e.status < 500) return { lost: e };
      if (++failed >= OP_GIVE_UP) return { lost: e };
      continue;
    }
    failed = 0;
    if (v.decision_state !== "pending") return { status: 200, body: v };
  }
}

// notSent says that the server refused a request before starting
// anything for it. After a request whose answer was lost, an earlier one
// with the same key may still have been taken.
function notSent(ans, retried) {
  const v = ans.body;
  const why = ans.status === 401
    ? "the server does not accept this tab's token; open the URL gogol serve printed"
    : (v.message || "the server answered " + ans.status);
  return el("p", { class: "notice error" }, "The decision was not sent: " + why + " (" + v.error + ")." +
    (retried ? " An earlier request for it got no answer and may have been taken: look at the run." : ""));
}

// outcomeText says what became of a decision, and whether it was taken.
function outcomeText(ans) {
  const v = ans.body || {};
  const op = v.operation ? " (operation " + v.operation + ")" : "";
  const again = " The run is shown below as it is now: decide again on what it shows.";
  if (v.error === "idempotency_conflict") {
    // The operation named is another request's: its outcome is not this one's.
    return [el("p", { class: "notice error" }, "The decision was not sent: its key was used for another request" + op + "." + again), false];
  }
  switch (v.decision_state) {
    case "accepted":
      return [el("p", { class: "notice" }, "Decision taken: gogol resume recorded it as journal event " + v.journal_seq + op + ". The run goes on."), true];
    case "refused":
      if (v.refusal_reason === "stale_state") {
        return [el("p", { class: "notice error" }, "The run changed after this page showed it, so nothing was decided" + op + "." + again), false];
      }
      if (v.refusal_reason === "run_owned") {
        return [el("p", { class: "notice error" }, "Another gogol process is running this run, so nothing was decided" + op + "." + again), false];
      }
      return [el("div", { class: "notice error" }, el("p", {}, "gogol resume refused the decision" + op + "; no decision was recorded." + again),
        v.message ? el("pre", { class: "log" }, v.message) : null), false];
    case "unknown":
      return [el("div", { class: "notice error" },
        el("p", {}, "gogol resume ended without saying whether it took the decision" + op + ": some of it may have been applied." + again),
        v.output_tail ? el("pre", { class: "log" }, v.output_tail) : null), false];
    default:
      return [el("p", { class: "notice error" }, "The server gave no outcome" + op + ": the decision may have been taken." + again), false];
  }
}
