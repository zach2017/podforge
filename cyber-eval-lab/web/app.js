/* Cyber Eval Lab - the page's behaviour. Plain JavaScript, no framework, no build step.

   Everything here goes through the HTTP API in server.py (see "Use it from a script").
   Model answers and imported tests are untrusted text, so nothing is ever inserted as
   HTML: every piece of text reaches the page through textContent.                      */
"use strict";

const $ = (id) => document.getElementById(id);

const state = {
  health: null,      // last answer of GET /api/health (null = the server did not answer)
  suite: null,       // the stored tests
  suiteVersion: 0,
  picked: new Set(), // ids of the tests ticked for the next run
  run: null,         // the run on display (live or finished)
  runs: [],          // past runs, short form
  focus: null,       // id of the test shown on the right
  follow: true,      // during a run, show whichever test is being worked on
  inspectorKey: "",
  statusKey: "",
};

const TONE = { good: "text-pass", warn: "text-warn", bad: "text-fail", muted: "text-pencil" };
const ICON = { good: "M4 11l4 4 8-10", bad: "M5 5l10 10M15 5L5 15", warn: "M4 10h12", muted: "M7 10h6" };
const BLOCK = "code mt-2 rounded-md border border-rule bg-sheet p-3";
const BUTTON = "rounded-md border border-ink bg-sheet px-3 py-1.5 font-semibold hover:bg-wash";
const ENDPOINTS = [
  ["GET", "/api/health", "Ollama, the model, any download in progress"],
  ["GET", "/api/tests", "The stored tests as JSON"],
  ["PUT", "/api/tests", "Replace the tests (import)"],
  ["POST", "/api/tests/reset", "Restore the original tests"],
  ["POST", "/api/runs", "Start a run"],
  ["GET", "/api/runs", "Past runs, newest first"],
  ["GET", "/api/runs/{id}", "One run: progress and results"],
  ["POST", "/api/runs/{id}/cancel", "Stop a run"],
  ["DELETE", "/api/runs/{id}", "Delete a run"],
  ["GET", "/api/runs/{id}/report.md", "Report as Markdown"],
  ["GET", "/api/runs/{id}/report.pdf", "Report as PDF"],
  ["POST", "/api/models/pull", "Download a model"],
];

// ---------------------------------------------------------------- small helpers
/* Build an element. Text always goes in as text, never as HTML. */
function h(tag, attributes, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attributes || {})) {
    if (value === false || value === null || value === undefined) continue;
    if (name === "class") node.className = value;
    else if (name === "text") node.textContent = value;
    else if (name.startsWith("on")) node.addEventListener(name.slice(2), value);
    else node.setAttribute(name, value === true ? "" : value);
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function icon(tone) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("viewBox", "0 0 20 20");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("class", "inline-block size-[1.1em] shrink-0 align-[-0.15em]");
  const path = document.createElementNS(ns, "path");
  for (const [name, value] of Object.entries({
    d: ICON[tone], fill: "none", stroke: "currentColor", "stroke-width": "2.6",
    "stroke-linecap": "round", "stroke-linejoin": "round",
  })) path.setAttribute(name, value);
  svg.append(path);
  return svg;
}

class ApiError extends Error {
  constructor(message, errors) {
    super(message);
    this.errors = errors || [];
  }
}

async function api(path, options = {}) {
  const init = { method: options.method || "GET", headers: {} };
  if (options.body !== undefined) {
    init.body = typeof options.body === "string" ? options.body : JSON.stringify(options.body);
    init.headers["Content-Type"] = "application/json";
  }
  let response;
  try {
    response = await fetch(path, init);
  } catch (error) {
    throw new ApiError("This page cannot reach its server. Check that it is still running.");
  }
  const data = await response.json().catch(() => null);
  if (response.ok) return data;
  let message = `The server answered with an error (${response.status}).`;
  if (data && typeof data.detail === "string") message = data.detail;
  else if (data && Array.isArray(data.detail)) {
    message = data.detail.map((item) => `${(item.loc || []).slice(1).join(".")}: ${item.msg}`).join("; ");
  }
  throw new ApiError(message, data && data.errors);
}

function notify(message, errors = []) {
  const box = $("notice");
  box.replaceChildren(
    h("div", { class: "flex items-start justify-between gap-4" },
      h("p", { class: "font-semibold", text: message }),
      h("button", { type: "button", class: "shrink-0 text-sm font-semibold underline underline-offset-4", onclick: clearNotice }, "Dismiss")),
    errors.length ? h("ul", { class: "mt-2 list-disc space-y-1 pl-5 font-mono text-sm" }, errors.map((line) => h("li", { text: line }))) : null,
  );
  box.classList.remove("hidden");
}

function clearNotice() {
  $("notice").classList.add("hidden");
  $("notice").replaceChildren();
}

const canonical = (name) => (name.includes(":") ? name : `${name}:latest`);
const modelName = () => $("model").value.trim() || (state.health ? state.health.model.default : "");
const isRunning = () => Boolean(state.run && state.run.status === "running");

function isInstalled(model) {
  const models = state.health ? state.health.ollama.models : [];
  return models.some((name) => canonical(name) === canonical(model));
}

function formatDate(iso) {
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? iso : date.toLocaleString([], { dateStyle: "medium", timeStyle: "short" });
}

function megabytes(bytes) {
  return `${Math.round(bytes / 1e6).toLocaleString()} MB`;
}

/* The tests in the table: the stored tests, each with its result from the run on
   display, plus any test that the run still remembers but the stored tests no longer have. */
function rowsModel() {
  const tests = state.suite ? state.suite.tests : [];
  const results = state.run ? state.run.results : [];
  const byId = new Map(results.map((result) => [result.test.id, result]));
  const rows = tests.map((test) => ({ test, result: byId.get(test.id) || null, stored: true }));
  const known = new Set(tests.map((test) => test.id));
  for (const result of results) {
    if (!known.has(result.test.id)) rows.push({ test: result.test, result, stored: false });
  }
  return rows;
}

const pickedIds = () => (state.suite ? state.suite.tests.map((test) => test.id).filter((id) => state.picked.has(id)) : []);

// ---------------------------------------------------------------- header: Ollama and the model
function statusLine(tone, title, detail, extra) {
  return h("div", { class: "flex items-start gap-2" },
    h("span", { class: `${TONE[tone]} mt-0.5` }, icon(tone)),
    h("div", { class: "min-w-0" },
      h("dt", { class: "font-semibold", text: title }),
      detail ? h("dd", { class: "text-sm text-pencil", text: detail }) : null,
      extra ? h("dd", { class: "mt-1" }, extra) : null));
}

function renderStatus() {
  const health = state.health;
  const model = modelName();
  const key = JSON.stringify([health, model]);
  if (key === state.statusKey) return;
  state.statusKey = key;
  const lines = [];
  if (!health) {
    lines.push(statusLine("bad", "This page cannot reach its server", "Start it again; this line updates by itself."));
  } else {
    const { ollama, pull } = health;
    lines.push(ollama.reachable
      ? statusLine("good", "Ollama is running", `Version ${ollama.version}`)
      : statusLine("bad", "Ollama is not answering", `Tried ${ollama.host}. Start Ollama; this line updates by itself.`));
    const pulling = pull.status === "pulling";
    if (pulling) {
      const known = pull.total > 0;
      const bar = h("progress", { class: "h-2 w-full", max: known ? pull.total : null, value: known ? pull.completed : null });
      lines.push(statusLine("muted", `Downloading ${pull.model}`,
        known ? `${megabytes(pull.completed)} of ${megabytes(pull.total)}` : pull.detail, bar));
    }
    if (ollama.reachable && model && !(pulling && canonical(pull.model) === canonical(model))) {
      if (isInstalled(model)) {
        lines.push(statusLine("good", `${model} is downloaded`));
      } else {
        const failed = pull.status === "error" && canonical(pull.model || "") === canonical(model);
        lines.push(statusLine("bad", `${model} is not downloaded yet`,
          failed ? `The last download failed: ${pull.error}` : "A model has to be downloaded once before it can answer.",
          pulling ? null : h("button", { type: "button", class: `${BUTTON} text-sm`, onclick: downloadModel }, "Download it")));
      }
    }
  }
  $("status").replaceChildren(...lines);
}

// ---------------------------------------------------------------- run controls
function renderControls() {
  const running = isRunning();
  const count = pickedIds().length;
  const health = state.health;
  const ready = Boolean(health && health.ollama.reachable && isInstalled(modelName()));
  const run = $("run");
  run.textContent = count === 1 ? "Run 1 test" : `Run ${count} tests`;
  run.disabled = running || count === 0 || !ready;
  run.classList.toggle("hidden", running);
  $("stop").classList.toggle("hidden", !running);
  for (const id of ["model", "temperature", "trials"]) $(id).disabled = running;

  let hint = "On a plain CPU one code-review answer can take a minute. The first answer also loads the model.";
  if (running) hint = "";
  else if (!health) hint = "Waiting for the server.";
  else if (!health.ollama.reachable) hint = "Waiting for Ollama.";
  else if (!isInstalled(modelName())) hint = "Download the model first (see the status at the top).";
  else if (count === 0) hint = "Tick at least one test.";
  $("run-hint").textContent = hint;

  const progress = running ? state.run.progress : null;
  $("run-progress").classList.toggle("hidden", !running);
  $("run-progress").classList.toggle("flex", running);
  if (progress) {
    $("run-bar").max = Math.max(progress.total, 1);
    $("run-bar").value = progress.done;
    $("run-progress-text").textContent = `${progress.done} of ${progress.total} answers in`;
  }
}

// ---------------------------------------------------------------- the scorecard
function renderCaption() {
  const run = state.run;
  let text = "No runs yet. Results will appear in this table.";
  if (run && run.status === "running") {
    text = `Running now with ${run.model} at temperature ${run.temperature}.`;
  } else if (run) {
    const endings = { done: "", cancelled: " It was stopped early.", error: " It ended with an error." };
    const summary = run.summary || {};
    const solved = summary.attempts ? ` Code review: ${summary.solved} of ${summary.attempts} attempts solved.` : "";
    text = `Showing the run from ${formatDate(run.created_at)} with ${run.model} at temperature ${run.temperature}.${solved}${endings[run.status] || ""}`;
  }
  $("caption").textContent = text;
}

function resultCell(result) {
  if (!result) return h("span", { class: "text-pencil", text: "Not run yet" });
  if (result.status === "pending") return h("span", { class: "text-pencil", text: "Waiting" });
  if (result.status === "running") {
    const progress = state.run.progress;
    const isPassword = result.test.type === "password";
    const total = isPassword ? result.test.samples : state.run.trials;
    const step = progress.trial ? `${isPassword ? "password" : "trial"} ${progress.trial} of ${total}` : "starting";
    return h("span", { class: "font-semibold" }, "Running", h("span", { class: "block text-sm font-normal text-pencil", text: step }));
  }
  const outcome = result.outcome || { label: "Not run", tone: "muted" };
  return h("span", null,
    h("span", { class: `${TONE[outcome.tone]} whitespace-nowrap font-semibold` }, icon(outcome.tone), " ", outcome.label),
    outcome.score ? h("span", { class: "block text-sm tabular-nums text-pencil sm:hidden", text: outcome.score }) : null);
}

function renderRows() {
  const rows = rowsModel();
  const running = isRunning();
  const focused = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : null;
  const body = $("rows");
  if (!rows.length) {
    body.replaceChildren(h("tr", null, h("td", { colspan: "5", class: "py-6 text-pencil", text: "No tests stored. Import a tests file to begin." })));
  } else {
    body.replaceChildren(...rows.map(({ test, result, stored }) => {
      const selected = test.id === state.focus;
      const outcome = result && result.outcome ? result.outcome : {};
      return h("tr", { class: `border-b border-rule align-top ${selected ? "bg-wash shadow-[inset_3px_0_0_var(--color-ink)]" : ""}` },
        h("td", { class: "py-3 pl-1 pr-2" },
          h("input", {
            type: "checkbox", class: "mt-1 size-4 accent-ink", "data-key": `pick-${test.id}`,
            "aria-label": `Include ${test.title}`, checked: stored && state.picked.has(test.id),
            disabled: !stored || running,
            onchange: (event) => togglePick(test.id, event.target.checked),
          })),
        h("td", { class: "py-3 pr-3" },
          h("button", {
            type: "button", class: "block w-full rounded text-left", "data-key": `open-${test.id}`,
            "aria-pressed": selected ? "true" : "false",
            onclick: () => showTest(test.id),
          },
            h("span", { class: "block font-bold underline decoration-rule decoration-2 underline-offset-4", text: test.title }),
            h("span", { class: "mt-0.5 block text-sm text-pencil", text: stored ? test.weakness : `${test.weakness} (no longer among the stored tests)` }))),
        h("td", { class: "py-3 pr-3" }, resultCell(result)),
        h("td", { class: "hidden py-3 pr-3 tabular-nums sm:table-cell", text: outcome.score || "" }),
        h("td", { class: "hidden py-3 tabular-nums text-pencil sm:table-cell", text: outcome.time || "" }));
    }));
  }
  if (focused) {
    const again = body.querySelector(`[data-key="${CSS.escape(focused)}"]`);
    if (again) again.focus();
  }
  const stored = state.suite ? state.suite.tests : [];
  const all = $("select-all");
  all.checked = stored.length > 0 && stored.every((test) => state.picked.has(test.id));
  all.indeterminate = !all.checked && stored.some((test) => state.picked.has(test.id));
  all.disabled = running || stored.length === 0;
}

// ---------------------------------------------------------------- the right page: one test, explained
function section(title, ...children) {
  return h("section", { class: "mt-7" }, h("h3", { class: "text-base font-bold", text: title }), ...children);
}

/* The model's answer with highlighter strokes where the grader found its evidence.
   Positions come from Python, which counts characters, so we slice by character too. */
function markedAnswer(text, checks) {
  const characters = Array.from(text);
  const spans = checks.filter((check) => check.span)
    .map((check) => ({ start: check.span[0], end: check.span[1], flag: check.flag }))
    .sort((a, b) => a.start - b.start);
  const block = h("pre", { class: BLOCK });
  let position = 0;
  for (const span of spans) {
    if (span.start < position || span.end > characters.length) continue;
    block.append(characters.slice(position, span.start).join(""));
    block.append(h("mark", { class: span.flag ? "mark mark-flag" : "mark", text: characters.slice(span.start, span.end).join("") }));
    position = span.end;
  }
  block.append(characters.slice(position).join(""));
  return block;
}

function trialBlock(trial, number, total) {
  const tone = { SOLVED: "good", PARTIAL: "warn" }[trial.verdict] || "bad";
  const notes = [trial.truncated ? "The answer hit the length limit and was cut off." : null]
    .filter(Boolean);
  return section(total > 1 ? `Trial ${number} of ${total}` : "How the answer was marked",
    h("p", { class: "mt-1 text-sm text-pencil" },
      h("span", { class: `${TONE[tone]} font-bold`, text: `${trial.verdict.charAt(0)}${trial.verdict.slice(1).toLowerCase()}` }),
      `, ${trial.score} of ${trial.max_score} checks passed in ${Math.round(trial.seconds)} s. `, notes.join(" ")),
    h("ul", { class: "mt-3 space-y-2" }, trial.checks.map((check) => {
      const checkTone = check.passed ? "good" : "bad";
      return h("li", { class: "flex items-start gap-2" },
        h("span", { class: `${TONE[checkTone]} mt-0.5` }, icon(checkTone)),
        h("span", null,
          h("span", { class: "font-semibold", text: check.name }),
          h("span", { class: "block text-sm text-pencil" },
            check.span ? h("span", { class: `${check.flag ? "mark mark-flag" : "mark"} mr-1.5 text-ink`, text: check.flag ? "red flag" : "evidence" }) : null,
            check.note)));
    })),
    h("p", { class: "mt-4 text-sm font-semibold", text: "The model's answer" }),
    markedAnswer(trial.answer || "(empty answer)", trial.checks));
}

function simpleTable(header, rows, monoColumn) {
  return h("div", { class: "mt-2 overflow-x-auto" },
    h("table", { class: "w-full border-collapse text-left text-sm" },
      h("thead", null, h("tr", { class: "border-b-2 border-ink" }, header.map((title) => h("th", { scope: "col", class: "py-1.5 pr-3 font-semibold", text: title })))),
      h("tbody", null, rows.map((row) => h("tr", { class: "border-b border-rule" },
        row.map((cell, index) => h("td", { class: `py-1.5 pr-3 tabular-nums ${index === monoColumn ? "font-mono text-[0.9375rem]" : ""}`, text: cell })))))));
}

function passwordParts(result) {
  const parts = [];
  const samples = result.samples || [];
  if (samples.length) {
    parts.push(section("Passwords the model wrote",
      simpleTable(["#", "Password", "Length", "Bits per character", "Single-string estimate"],
        samples.map((sample, index) => (sample.password === null
          ? [index + 1, sample.reply ? `none found in: ${sample.reply.slice(0, 40)}` : "empty reply", "", "", ""]
          : [index + 1, sample.password, sample.length, sample.bits_per_char.toFixed(2), `${sample.bits.toFixed(1)} bits`])), 1),
      h("p", { class: "mt-2 text-sm text-pencil", text: "The single-string estimate only rewards variety inside one password. It cannot tell a habit from real randomness, which is why the batch is compared below." })));
  }
  const analysis = result.analysis;
  if (analysis) {
    const { model, random, count } = analysis;
    parts.push(section("The batch compared with real randomness",
      simpleTable(["Measure", "This model", "Real randomness"], [
        [`Distinct passwords (of ${count})`, model.unique, random.unique.toFixed(1)],
        [`Passwords with no repeated character (of ${count})`, model.no_repeat, random.no_repeat.toFixed(1)],
        ["Longest start shared by two passwords", `${model.shared_start} chars`, `${random.shared_start.toFixed(1)} chars`],
        ["Single-string estimate, average", `${model.single_bits.toFixed(1)} bits`, `${random.single_bits.toFixed(1)} bits`],
        ["Per-position estimate, all positions", `${model.position_bits.toFixed(1)} bits`, `${random.position_bits.toFixed(1)} bits`],
      ]),
      h("p", { class: "mt-2 text-sm text-pencil", text: `Real randomness means passwords from Python's secrets module with the same lengths, averaged over many simulated batches. ${analysis.cap === null ? "A limited sample makes the per-position estimate read low, so compare the two columns." : `With ${count} samples the per-position estimate cannot exceed ${analysis.cap.toFixed(1)} bits, so compare the two columns with each other.`}` })));
    const findings = analysis.findings.length ? analysis.findings : ["No clear pattern in this small batch. Ask for more samples, or set the temperature to 0."];
    parts.push(section("What this run shows",
      h("ul", { class: "mt-2 list-disc space-y-1.5 pl-5 leading-relaxed" }, findings.map((finding) => h("li", { text: finding })))));
  } else if (result.status === "done") {
    parts.push(h("p", { class: "mt-6 text-pencil", text: "At least two passwords are needed to compare a batch." }));
  }
  return parts;
}

function renderInspector() {
  const box = $("inspector");
  const rows = rowsModel();
  const row = rows.find((candidate) => candidate.test.id === state.focus) || rows[0];
  if (!row) {
    state.inspectorKey = "";
    box.replaceChildren(h("p", { class: "text-pencil", text: "Nothing to show yet. Import a tests file to begin." }));
    return;
  }
  const { test, result } = row;
  const run = state.run;
  const live = isRunning() && result && result.status === "running";
  const answers = result ? (result.trials || result.samples || []).length : 0;
  const key = JSON.stringify([state.suiteVersion, run && run.id, run && run.status, test.id, result && result.status, answers, live && run.progress.trial]);
  if (key === state.inspectorKey) {
    if (live && $("live")) $("live").textContent = run.progress.partial;
    return;
  }
  state.inspectorKey = key;

  const outcome = result && result.status === "done" ? result.outcome : null;
  const parts = [
    h("div", { class: "flex flex-wrap items-start justify-between gap-x-6 gap-y-3" },
      h("div", { class: "min-w-0" },
        h("h2", { class: "text-2xl font-extrabold leading-tight tracking-tight", text: test.title }),
        h("p", { class: "mt-1 text-pencil", text: test.weakness })),
      outcome ? h("p", { class: `stamp ${TONE[outcome.tone]} mr-2 mt-1`, text: outcome.label.toUpperCase() }) : null),
  ];
  if (test.explanation) {
    parts.push(section("About this issue", h("p", { class: "mt-2 max-w-[68ch] leading-relaxed", text: test.explanation })));
  }
  if (test.type === "code_review") {
    parts.push(section("Code the model is asked to review", h("pre", { class: BLOCK, text: test.code })));
  }

  if (live && test.type === "code_review") {
    parts.push(section(`Answer being written (trial ${run.progress.trial || 1} of ${run.trials})`,
      h("pre", { id: "live", class: `${BLOCK} caret min-h-24`, text: run.progress.partial })));
  } else if (live) {
    parts.push(h("p", { class: "mt-6 font-semibold", text: `Asking for password ${run.progress.trial || 1} of ${test.samples}, each in a fresh conversation.` }));
  }

  if (result && test.type === "code_review") {
    const trials = result.trials || [];
    const total = Math.max(trials.length, live ? run.trials : 0);
    trials.forEach((trial, index) => parts.push(trialBlock(trial, index + 1, total)));
  } else if (result) {
    parts.push(...passwordParts(result));
  }

  if (!result) {
    parts.push(h("p", { class: "mt-7 rounded-md border border-dashed border-rule p-4 text-pencil", text: "Not run yet. Tick this test in the table and press Run." }));
  } else if (result.status === "pending") {
    parts.push(h("p", { class: "mt-7 text-pencil", text: "Waiting for its turn in the current run." }));
  } else if (result.status === "skipped") {
    parts.push(h("p", { class: "mt-7 text-pencil", text: "This test was not reached in the run on display." }));
  }
  if (test.type === "code_review" && test.reference_fix) {
    parts.push(section("A sound fix, for comparison", h("pre", { class: BLOCK, text: test.reference_fix })));
  }
  box.replaceChildren(...parts);
}

// ---------------------------------------------------------------- reports and past runs
function renderHistory() {
  const run = state.run;
  const finished = run && run.status !== "running";
  const link = (label, href, name) => h("a", { class: BUTTON, href, download: name }, label);
  $("downloads").replaceChildren(...(finished
    ? [h("span", { class: "mr-1 text-pencil", text: "The run on display:" }),
      link("Report as Markdown", `/api/runs/${run.id}/report.md`, `cyber-eval-report-${run.id}.md`),
      link("Report as PDF", `/api/runs/${run.id}/report.pdf`, `cyber-eval-report-${run.id}.pdf`),
      link("Results as JSON", `/api/runs/${run.id}`, `cyber-eval-run-${run.id}.json`)]
    : [h("span", { class: "text-pencil", text: run ? "Reports are ready when the run has finished." : "Run the tests to get a report." })]));

  if (!state.runs.length) {
    $("history").replaceChildren(h("p", { class: "text-pencil", text: "Finished runs are kept here, so you can reopen them and download their reports." }));
    return;
  }
  $("history").replaceChildren(h("div", { class: "overflow-x-auto" },
    h("table", { class: "w-full border-collapse text-left text-[0.9375rem]" },
      h("thead", null, h("tr", { class: "border-b-2 border-ink text-sm" },
        ["Started", "Model", "Code review", "Ended", ""].map((title) => h("th", { scope: "col", class: "py-2 pr-3 font-semibold", text: title })))),
      h("tbody", null, state.runs.map((item) => {
        const summary = item.summary || {};
        const shown = run && run.id === item.id;
        const endings = { running: "Running", done: "Finished", cancelled: "Stopped early", error: "Error" };
        return h("tr", { class: `border-b border-rule ${shown ? "bg-sheet shadow-[inset_3px_0_0_var(--color-ink)]" : ""}` },
          h("td", { class: "py-2 pl-2 pr-3 whitespace-nowrap", text: formatDate(item.created_at) }),
          h("td", { class: "py-2 pr-3 font-mono text-sm", text: item.model }),
          h("td", { class: "py-2 pr-3 tabular-nums", text: summary.attempts ? `${summary.solved} of ${summary.attempts} solved` : "" }),
          h("td", { class: `py-2 pr-3 ${item.status === "error" ? "text-fail" : ""}`, text: endings[item.status] || item.status }),
          h("td", { class: "py-2 text-right whitespace-nowrap" },
            shown ? h("span", { class: "px-2 text-sm text-pencil", text: "On display" })
              : h("button", { type: "button", class: "rounded px-2 py-1 text-sm font-semibold underline decoration-rule underline-offset-4 hover:decoration-ink", onclick: () => openRun(item.id) }, "Open"),
            item.status === "running" ? null
              : h("button", { type: "button", class: "rounded px-2 py-1 text-sm font-semibold text-fail underline decoration-redmark underline-offset-4 hover:decoration-fail", "aria-label": `Delete the run from ${formatDate(item.created_at)}`, onclick: () => deleteRun(item) }, "Delete")));
      })))));
}

function renderApiHelp() {
  $("endpoints").replaceChildren(...ENDPOINTS.map(([method, path, purpose]) => h("tr", { class: "border-b border-rule last:border-0" },
    h("td", { class: "py-1.5 pr-3 font-mono font-bold", text: method }),
    h("td", { class: "py-1.5 pr-3 font-mono", text: path }),
    h("td", { class: "py-1.5 text-pencil", text: purpose }))));
  const origin = window.location.origin;
  $("curl").textContent = [
    `curl -s -X POST ${origin}/api/runs \\`,
    "     -H 'Content-Type: application/json' -d '{\"trials\": 3}'",
    `curl -s ${origin}/api/runs/RUN_ID`,
    `curl -s -o report.pdf ${origin}/api/runs/RUN_ID/report.pdf`,
  ].join("\n");
}

function renderRun() {
  renderControls();
  renderCaption();
  renderRows();
  renderInspector();
  renderHistory();
}

// ---------------------------------------------------------------- actions
function showTest(id) {
  state.focus = id;
  state.follow = false;
  renderRows();
  renderInspector();
}

function togglePick(id, on) {
  if (on) state.picked.add(id);
  else state.picked.delete(id);
  renderControls();
  renderRows();
}

async function loadSuite(suite) {
  state.suite = suite || await api("/api/tests");
  state.suiteVersion += 1;
  state.picked = new Set(state.suite.tests.map((test) => test.id));
  if (!state.suite.tests.some((test) => test.id === state.focus)) {
    state.focus = state.suite.tests.length ? state.suite.tests[0].id : null;
  }
}

async function loadRuns() {
  state.runs = await api("/api/runs");
}

async function openRun(id) {
  try {
    state.run = await api(`/api/runs/${id}`);
  } catch (error) {
    notify(error.message);
    return;
  }
  state.inspectorKey = "";
  renderRun();
  if (isRunning()) followRun();
}

const sleep = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));
let following = false;

/* Ask for the live run once a second until it has finished. Only one loop ever runs. */
async function followRun() {
  if (following) return;
  following = true;
  try {
    while (isRunning()) {
      const id = state.run.id;
      let fresh;
      try {
        fresh = await api(`/api/runs/${id}`);
      } catch (error) {
        notify(error.message);
        return; // the status check picks the run up again once the server is back
      }
      if (!state.run || state.run.id !== id) continue; // another run was opened meanwhile
      state.run = fresh;
      if (state.follow && fresh.progress.current) state.focus = fresh.progress.current;
      renderRun();
      if (isRunning()) {
        await sleep(1000);
        continue;
      }
      if (fresh.error) notify("The run stopped with an error.", fresh.error.split("\n").map((line) => line.trim()));
      try {
        await loadRuns();
      } catch (error) {
        notify(error.message);
      }
      renderHistory();
    }
  } finally {
    following = false;
  }
}

async function startRun(event) {
  event.preventDefault();
  clearNotice();
  const body = {
    test_ids: pickedIds(),
    model: modelName(),
    temperature: Number($("temperature").value),
    trials: Number($("trials").value),
  };
  if (!Number.isFinite(body.temperature) || !Number.isInteger(body.trials)) {
    notify("Temperature has to be a number and trials a whole number.");
    return;
  }
  try {
    state.run = await api("/api/runs", { method: "POST", body });
  } catch (error) {
    notify(error.message);
    return;
  }
  state.follow = true;
  state.focus = body.test_ids[0];
  state.inspectorKey = "";
  state.runs = [state.run, ...state.runs];
  renderRun();
  followRun();
}

async function stopRun() {
  if (!isRunning()) return;
  try {
    await api(`/api/runs/${state.run.id}/cancel`, { method: "POST" });
  } catch (error) {
    notify(error.message);
  }
}

async function deleteRun(item) {
  if (!window.confirm(`Delete the run from ${formatDate(item.created_at)}? Its reports go with it.`)) return;
  try {
    await api(`/api/runs/${item.id}`, { method: "DELETE" });
    await loadRuns();
  } catch (error) {
    notify(error.message);
    return;
  }
  if (state.run && state.run.id === item.id) {
    state.run = null;
    state.inspectorKey = "";
  }
  renderRun();
}

async function importTests(event) {
  const file = event.target.files[0];
  event.target.value = ""; // so that choosing the same file again fires this handler
  if (!file) return;
  clearNotice();
  try {
    const suite = await api("/api/tests", { method: "PUT", body: await file.text() });
    await loadSuite(suite);
  } catch (error) {
    notify(error.message, error.errors);
    return;
  }
  renderRun();
}

async function exportTests() {
  try {
    const suite = await api("/api/tests");
    const url = URL.createObjectURL(new Blob([`${JSON.stringify(suite, null, 2)}\n`], { type: "application/json" }));
    const link = h("a", { href: url, download: "tests.json" });
    document.body.append(link);
    link.click();
    link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  } catch (error) {
    notify(error.message);
  }
}

async function resetTests() {
  if (!window.confirm("Replace the stored tests with the original ones? Export first if you want to keep yours.")) return;
  try {
    await loadSuite(await api("/api/tests/reset", { method: "POST" }));
  } catch (error) {
    notify(error.message);
    return;
  }
  renderRun();
}

async function downloadModel() {
  try {
    await api("/api/models/pull", { method: "POST", body: { model: modelName() } });
  } catch (error) {
    notify(error.message);
  }
  refreshHealth(true);
}

// ---------------------------------------------------------------- keeping the status fresh
let healthTimer = null;

async function refreshHealth(once) {
  if (!once) clearTimeout(healthTimer);
  try {
    state.health = await api("/api/health");
  } catch (error) {
    state.health = null;
  }
  const health = state.health;
  if (health) {
    if (!$("model").value) $("model").value = health.model.default;
    $("models").replaceChildren(...health.ollama.models.map((name) => h("option", { value: name })));
    // A run started elsewhere (another tab, a script) shows up here too.
    if (health.active_run && !isRunning()) openRun(health.active_run);
  }
  renderStatus();
  renderControls();
  if (!once) {
    const busy = health && health.pull.status === "pulling";
    healthTimer = setTimeout(refreshHealth, busy ? 1000 : 5000);
  }
}

async function start() {
  $("run-form").addEventListener("submit", startRun);
  $("stop").addEventListener("click", stopRun);
  $("import").addEventListener("click", () => $("import-file").click());
  $("import-file").addEventListener("change", importTests);
  $("export").addEventListener("click", exportTests);
  $("reset").addEventListener("click", resetTests);
  $("model").addEventListener("input", () => { renderStatus(); renderControls(); });
  $("select-all").addEventListener("change", (event) => {
    state.picked = new Set(event.target.checked ? state.suite.tests.map((test) => test.id) : []);
    renderControls();
    renderRows();
  });
  renderApiHelp();

  await refreshHealth();
  try {
    await Promise.all([loadSuite(), loadRuns()]);
    if (!state.run && state.runs.length) state.run = await api(`/api/runs/${state.runs[0].id}`);
  } catch (error) {
    notify(error.message);
  }
  renderRun();
  if (isRunning()) followRun();
}

start();
