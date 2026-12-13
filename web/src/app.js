// podforge dashboard.
//
// Plain ES modules, no framework and no build step for the JavaScript: the
// page is small enough that a 40-line DOM helper is all the abstraction it
// needs. Everything is rendered with DOM APIs (never innerHTML), so data from
// the cluster can never be interpreted as markup.

"use strict";

// ---------------------------------------------------------------------------
// DOM helpers
// ---------------------------------------------------------------------------

const $ = (selector, root = document) => root.querySelector(selector);
const $$ = (selector, root = document) => Array.from(root.querySelectorAll(selector));

/** Create an element. attrs: class, text, dataset, on<Event>, any attribute. */
function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (value === false || value === null || value === undefined) continue;
    if (key === "class") el.className = value;
    else if (key === "text") el.textContent = value;
    else if (key === "dataset") Object.assign(el.dataset, value);
    else if (key.startsWith("on") && typeof value === "function") el.addEventListener(key.slice(2).toLowerCase(), value);
    else if (value === true) el.setAttribute(key, "");
    else el.setAttribute(key, String(value));
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    el.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return el;
}

function show(el, visible) {
  el.hidden = !visible;
}

// ---------------------------------------------------------------------------
// API client
// ---------------------------------------------------------------------------

class APIError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

async function api(method, path, body) {
  const init = {
    method,
    credentials: "same-origin",
    cache: "no-store",
    // The custom header is what makes cross-site requests impossible: a
    // foreign page cannot add it without a CORS preflight the API never answers.
    headers: { Accept: "application/json", "X-Requested-With": "podforge" },
  };
  if (body !== undefined) {
    init.headers["Content-Type"] = "application/json";
    init.body = JSON.stringify(body);
  }
  let response;
  try {
    response = await fetch(path, init);
  } catch {
    throw new APIError(0, "The dashboard did not answer. Check that the cluster is running and try again.");
  }
  const text = await response.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { raw: text };
    }
  }
  if (!response.ok) {
    if (response.status === 401 && path !== "/api/v1/session") showLogin("Your session has ended. Sign in again.");
    throw new APIError(response.status, (data && data.error) || `The request failed with status ${response.status}.`);
  }
  return data;
}

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

const state = {
  meta: null,
  workspaces: [],
  volumes: [],
  certificates: [],
  expanded: new Set(),
  view: "workspaces",
  rendered: {},
  timer: null,
  issuedKeyPending: false,
};

const VIEWS = ["workspaces", "volumes", "certificates"];
const POLL_MS = 4000;
const HARD_FAILURES = new Set([
  "ImagePullBackOff", "ErrImagePull", "InvalidImageName", "CrashLoopBackOff",
  "CreateContainerConfigError", "CreateContainerError", "RunContainerError", "Failed",
]);

// ---------------------------------------------------------------------------
// Formatting
// ---------------------------------------------------------------------------

function plural(n, one, many = one + "s") {
  return `${n} ${n === 1 ? one : many}`;
}

function span(seconds) {
  const s = Math.max(0, Math.round(seconds));
  if (s < 60) return "less than a minute";
  const d = Math.floor(s / 86400);
  const hh = Math.floor((s % 86400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  if (d > 0) return hh > 0 ? `${d}d ${hh}h` : `${d}d`;
  if (hh > 0) return m > 0 ? `${hh}h ${m}m` : `${hh}h`;
  return `${m}m`;
}

function ago(iso) {
  if (!iso) return "";
  const seconds = (Date.now() - new Date(iso).getTime()) / 1000;
  return seconds < 60 ? "just now" : `${span(seconds)} ago`;
}

function secondsUntil(iso) {
  return (new Date(iso).getTime() - Date.now()) / 1000;
}

function dateTime(iso) {
  return new Date(iso).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

function cpuLabel(cpu) {
  if (cpu.endsWith("m")) {
    const cores = Number(cpu.slice(0, -1)) / 1000;
    return `${cores} CPU`;
  }
  return `${cpu} CPU`;
}

function cpuMillis(cpu) {
  return cpu.endsWith("m") ? Number(cpu.slice(0, -1)) : Number(cpu) * 1000;
}

function bytes(quantity) {
  const match = /^(\d+)(Mi|Gi)$/.exec(quantity);
  if (!match) return NaN;
  return Number(match[1]) * (match[2] === "Gi" ? 1024 ** 3 : 1024 ** 2);
}

function ttlLabel(seconds) {
  if (seconds % 86400 === 0) return plural(seconds / 86400, "day");
  if (seconds % 3600 === 0) return plural(seconds / 3600, "hour");
  return plural(Math.round(seconds / 60), "minute");
}

// ---------------------------------------------------------------------------
// Toasts
// ---------------------------------------------------------------------------

function toast(message, kind = "info") {
  const el = h("div", { class: `toast pointer-events-auto ${kind === "error" ? "toast-error" : ""}` },
    h("p", { class: "grow" }, message),
    h("button", { class: "shrink-0 cursor-pointer underline", type: "button", "aria-label": "Dismiss message", onclick: () => el.remove() }, "Dismiss"),
  );
  if (kind === "error") el.setAttribute("role", "alert");
  $("#toasts").append(el);
  setTimeout(() => el.remove(), kind === "error" ? 10000 : 5000);
}

function reportError(err) {
  if (err instanceof APIError && err.status === 401) return; // the sign-in view explains it
  toast(err.message || String(err), "error");
}

// ---------------------------------------------------------------------------
// Dialog plumbing
// ---------------------------------------------------------------------------

function dialogError(dialog, message) {
  const box = $("[data-error]", dialog);
  if (!box) return;
  box.textContent = message || "";
  show(box, Boolean(message));
}

function openDialog(dialog) {
  dialogError(dialog, "");
  dialog.showModal();
}

/** Run an async submit handler with the submit button disabled meanwhile. */
async function submitting(dialog, busyLabel, work) {
  const button = $('button[type="submit"]', dialog);
  const label = button.textContent;
  button.disabled = true;
  button.textContent = busyLabel;
  dialogError(dialog, "");
  try {
    await work();
    dialog.close();
  } catch (err) {
    if (!(err instanceof APIError && err.status === 401)) dialogError(dialog, err.message || String(err));
    else dialog.close();
  } finally {
    button.disabled = false;
    button.textContent = label;
  }
}

/**
 * Ask before doing something that ends sessions or destroys data.
 * Resolves to { confirmed, option } where option is the state of the
 * optional checkbox.
 */
function confirmAction({ title, text, action, danger = true, option = null }) {
  const dialog = $("#dlg-confirm");
  $("#dlg-confirm-title").textContent = title;
  $("#confirm-text").textContent = text;
  const ok = $("#confirm-ok");
  ok.textContent = action;
  ok.className = `btn ${danger ? "btn-danger-solid" : "btn-primary"}`;
  show($("#confirm-option"), Boolean(option));
  $("#confirm-option-input").checked = false;
  if (option) $("#confirm-option-text").textContent = option;
  return new Promise((resolve) => {
    const form = $("form", dialog);
    const finish = (confirmed) => {
      form.removeEventListener("submit", onSubmit);
      dialog.removeEventListener("close", onClose);
      resolve({ confirmed, option: $("#confirm-option-input").checked });
    };
    const onSubmit = (event) => {
      event.preventDefault();
      finish(true);
      dialog.close();
    };
    const onClose = () => finish(false);
    form.addEventListener("submit", onSubmit);
    dialog.addEventListener("close", onClose);
    openDialog(dialog);
  });
}

function download(filename, text) {
  const url = URL.createObjectURL(new Blob([text], { type: "application/octet-stream" }));
  const link = h("a", { href: url, download: filename });
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

async function copyText(text, what = "Copied") {
  try {
    await navigator.clipboard.writeText(text);
    toast(what);
  } catch {
    toast("Copying is blocked by the browser. Select the text and copy it by hand.", "error");
  }
}

// ---------------------------------------------------------------------------
// Sign in / out
// ---------------------------------------------------------------------------

function showLogin(message = "") {
  stopPolling();
  for (const dialog of $$("dialog[open]")) dialog.close();
  show($("#view-app"), false);
  show($("#view-login"), true);
  const error = $("#login-error");
  error.textContent = message;
  show(error, Boolean(message));
  $("#login-token").value = "";
  $("#login-token").focus();
}

async function showApp() {
  state.meta = await api("GET", "/api/v1/meta");
  show($("#view-login"), false);
  show($("#view-app"), true);
  $("#header-domain").textContent = state.meta.baseDomain;
  renderConnectHelp();
  route();
  await refresh();
  startPolling();
}

async function onLogin(event) {
  event.preventDefault();
  const button = $('#login-form button[type="submit"]');
  button.disabled = true;
  try {
    await api("POST", "/api/v1/session", { token: $("#login-token").value });
    await showApp();
  } catch (err) {
    const error = $("#login-error");
    error.textContent = err.message;
    show(error, true);
    $("#login-token").select();
  } finally {
    button.disabled = false;
  }
}

async function onLogout() {
  try {
    await api("DELETE", "/api/v1/session");
  } catch {
    // Signing out locally is still the right thing to do.
  }
  showLogin();
}

// ---------------------------------------------------------------------------
// Data refresh
// ---------------------------------------------------------------------------

async function refresh() {
  const [workspaces, volumes, certificates] = await Promise.allSettled([
    api("GET", "/api/v1/workspaces"),
    api("GET", "/api/v1/volumes"),
    api("GET", "/api/v1/certificates"),
  ]);
  const failed = [workspaces, volumes, certificates].find((r) => r.status === "rejected");
  if (failed && failed.reason instanceof APIError && failed.reason.status === 401) return;
  show($("#connection-lost"), Boolean(failed));
  if (workspaces.status === "fulfilled") state.workspaces = workspaces.value.items;
  if (volumes.status === "fulfilled") state.volumes = volumes.value.items;
  if (certificates.status === "fulfilled") state.certificates = certificates.value.items;
  render();
}

function startPolling() {
  stopPolling();
  state.timer = setInterval(() => {
    if (document.visibilityState === "visible") refresh().catch(() => {});
  }, POLL_MS);
}

function stopPolling() {
  if (state.timer) clearInterval(state.timer);
  state.timer = null;
}

/** Run an action, tell the user, and refresh so the change is visible at once. */
async function act(work, done) {
  try {
    await work();
    if (done) toast(done);
  } catch (err) {
    reportError(err);
  }
  await refresh().catch(() => {});
}

// ---------------------------------------------------------------------------
// Rendering
// ---------------------------------------------------------------------------

/** Re-render a table body only when its data changed, keeping keyboard focus. */
function renderInto(name, body, data, build) {
  // Relative times ("3m ago") change even when the data does not.
  const signature = JSON.stringify([data, Math.floor(Date.now() / 30000)]);
  if (state.rendered[name] === signature) return;
  state.rendered[name] = signature;
  const focusKey = document.activeElement && body.contains(document.activeElement)
    ? document.activeElement.dataset.focusKey
    : null;
  body.replaceChildren(...build());
  if (focusKey) {
    const target = $$("[data-focus-key]", body).find((el) => el.dataset.focusKey === focusKey);
    if (target) target.focus();
  }
}

function render() {
  renderWorkspaces();
  renderVolumes();
  renderCertificates();
}

function statusClass(phase) {
  if (phase === "Running" || phase === "Bound" || phase === "active") return "status-running";
  if (phase === "Stopped" || phase === "expired") return "status-stopped";
  if (phase === "Error" || phase === "revoked" || phase === "Lost" || HARD_FAILURES.has(phase)) return "status-error";
  return "status-working";
}

function statusPill(label, phase = label) {
  return h("span", { class: `status ${statusClass(phase)}` }, label);
}

// ---- workspaces -------------------------------------------------------------

function billets(ws) {
  const max = state.meta.workspaces.maxReplicas;
  const current = ws.stopped ? 0 : ws.replicas;
  const podsByIndex = new Map(ws.pods.map((p) => [p.index, p]));
  const slots = [];
  for (let i = 0; i < max; i++) {
    const pod = podsByIndex.get(i);
    let cls = "billet-free";
    let what = "free position";
    if (pod) {
      if (pod.ready) [cls, what] = ["billet-ready", "ready"];
      else if (HARD_FAILURES.has(pod.phase)) [cls, what] = ["billet-error", pod.phase];
      else [cls, what] = ["billet-working", pod.phase.toLowerCase()];
    } else if (i < ws.replicas) {
      [cls, what] = ws.stopped ? ["", "stopped"] : ["billet-working", "starting"];
    }
    const target = i + 1;
    const isCurrent = target === current;
    const label = isCurrent
      ? `${ws.name}: ${plural(target, "pod")} (current). Pod ${i} is ${what}.`
      : `Scale ${ws.name} to ${plural(target, "pod")}`;
    slots.push(h("button", {
      class: `billet ${cls}`, type: "button", title: label, "aria-label": label,
      disabled: isCurrent, dataset: { focusKey: `ws:${ws.name}:scale:${target}` },
      onclick: () => scaleWorkspace(ws, target),
    }));
  }
  const ready = ws.pods.filter((p) => p.ready).length;
  const text = ws.stopped ? "stopped" : `${ready} of ${ws.replicas} ready`;
  return h("div", { class: "flex flex-wrap items-center gap-x-3 gap-y-1" },
    h("div", { class: "billets", role: "group", "aria-label": `Pods of ${ws.name}: ${text}` }, slots),
    h("span", { class: "text-xs text-muted" }, text),
  );
}

function podRow(ws, pod) {
  const failing = HARD_FAILURES.has(pod.phase);
  return h("tr", {},
    h("td", { "data-label": "Pod", class: "font-mono text-xs" }, pod.name),
    h("td", { "data-label": "Status" }, h("div", { class: "min-w-0 flex-1" },
      statusPill(pod.phase === "Running" && pod.ready ? "Running" : pod.phase, pod.ready ? "Running" : pod.phase),
      failing && pod.message ? h("p", { class: "mt-1 max-w-md text-xs text-muted break-words" }, pod.message) : null)),
    h("td", { "data-label": "Restarts" }, String(pod.restarts)),
    h("td", { "data-label": "Node" }, pod.node || "not scheduled"),
    h("td", { "data-label": "Started" }, pod.startedAt ? ago(pod.startedAt) : ""),
    h("td", { "data-label": "Connect", class: "sm:text-right" },
      h("div", { class: "flex flex-wrap gap-2 md:justify-end" },
        state.meta.routing.enabled
          ? h("a", { class: "btn btn-sm", href: pod.httpUrl, target: "_blank", rel: "noopener noreferrer", dataset: { focusKey: `pod:${pod.name}:open` } }, "Open web page")
          : null,
        h("button", {
          class: "btn btn-sm", type: "button", dataset: { focusKey: `pod:${pod.name}:ssh` },
          onclick: () => copyText(`ssh ${pod.sshHost}`, `Copied: ssh ${pod.sshHost}`),
        }, "Copy SSH command"),
        h("button", {
          class: "btn btn-sm", type: "button", dataset: { focusKey: `pod:${pod.name}:restart` },
          onclick: () => act(() => api("DELETE", `/api/v1/workspaces/${ws.name}/pods/${pod.name}`), `Restarting ${pod.name}`),
        }, "Restart pod"),
      )),
  );
}

function workspaceDetail(ws) {
  const pods = ws.pods.length
    ? h("table", { class: "sub-table" },
        h("thead", {}, h("tr", {},
          ...["Pod", "Status", "Restarts", "Node", "Started"].map((t) => h("th", { scope: "col" }, t)),
          h("th", { scope: "col" }, h("span", { class: "sr-only" }, "Connect")))),
        h("tbody", {}, ws.pods.map((pod) => podRow(ws, pod))))
    : h("p", { class: "text-sm text-muted" }, ws.stopped
        ? "No pods are running. Start the workspace to bring them back with their home volumes."
        : "The pods are being created.");

  const volumes = h("div", { class: "flex flex-wrap items-center gap-2" },
    ws.volumes.map((v) => h("span", { class: "chip" },
      h("span", {}, v.name, " at ", h("span", { class: "font-mono" }, v.mountPath), v.readOnly ? " (read-only)" : ""),
      h("button", {
        type: "button", "aria-label": `Detach ${v.name} from ${ws.name}`, title: "Detach",
        dataset: { focusKey: `ws:${ws.name}:detach:${v.name}` }, onclick: () => detachVolume(ws.name, v.name),
      }, "×"))),
    ws.volumes.length === 0 ? h("span", { class: "text-sm text-muted" }, "No shared volumes.") : null,
    h("button", {
      class: "btn btn-sm", type: "button", dataset: { focusKey: `ws:${ws.name}:attach` },
      onclick: () => openAttach({ workspace: ws.name }),
    }, "Attach volume"),
  );

  const access = h("p", { class: "text-sm" },
    ws.certificates === 0
      ? "No certificate can log in yet. "
      : `${plural(ws.certificates, "certificate")} can log in over SSH as ${state.meta.ssh.user}. `,
    h("a", { class: "text-violet underline", href: "#certificates" }, ws.certificates === 0 ? "Issue or assign one" : "Manage certificates"));

  const facts = h("dl", { class: "grid gap-x-6 gap-y-3 text-sm md:grid-cols-[8rem_1fr]" },
    h("dt", { class: "text-muted" }, "Shared volumes"), h("dd", {}, volumes),
    h("dt", { class: "text-muted" }, "SSH access"), h("dd", {}, access),
    h("dt", { class: "text-muted" }, "Image"), h("dd", { class: "font-mono text-xs break-all" }, ws.image),
    h("dt", { class: "text-muted" }, "Created"), h("dd", {}, ws.createdAt ? `${dateTime(ws.createdAt)} (${ago(ws.createdAt)})` : ""),
  );
  return h("div", { class: "flex flex-col gap-5" }, pods, facts);
}

function workspaceRows(ws) {
  const expanded = state.expanded.has(ws.name);
  const detailId = `detail-${ws.name}`;
  const busy = ws.phase === "Deleting";
  const toggle = h("button", {
    class: "inline-flex cursor-pointer items-baseline gap-2 text-left text-base font-semibold",
    type: "button", "aria-expanded": String(expanded), "aria-controls": detailId,
    dataset: { focusKey: `ws:${ws.name}:toggle` },
    onclick: () => {
      if (expanded) state.expanded.delete(ws.name);
      else state.expanded.add(ws.name);
      renderWorkspaces();
    },
  }, h("span", { class: "inline-block w-3 text-muted", "aria-hidden": "true" }, expanded ? "▾" : "▸"), ws.name);

  const startStop = ws.stopped
    ? h("button", { class: "btn btn-sm", type: "button", disabled: busy, dataset: { focusKey: `ws:${ws.name}:start` },
        onclick: () => act(() => api("POST", `/api/v1/workspaces/${ws.name}/start`), `Starting ${ws.name}`) }, "Start")
    : h("button", { class: "btn btn-sm", type: "button", disabled: busy, dataset: { focusKey: `ws:${ws.name}:stop` },
        onclick: () => stopWorkspace(ws) }, "Stop");

  const main = h("tr", {},
    h("th", { scope: "row" }, toggle),
    h("td", { "data-label": "Pods" }, billets(ws)),
    h("td", { "data-label": "Status" }, h("div", { class: "min-w-0 flex-1" },
      statusPill(ws.phase),
      ws.message ? h("p", { class: "mt-1 max-w-sm text-xs text-muted break-words" }, ws.message) : null)),
    h("td", { "data-label": "Size" }, h("div", {},
      h("span", {}, `${cpuLabel(ws.cpu)}, ${ws.memory} memory`),
      h("span", { class: "block text-xs text-muted" }, `${ws.homeSize} home per pod`))),
    h("td", { class: "cell-actions" },
      h("div", { class: "inline-flex flex-wrap gap-2 md:flex-nowrap" },
        startStop,
        h("button", { class: "btn btn-sm", type: "button", disabled: busy || ws.stopped, dataset: { focusKey: `ws:${ws.name}:restart` },
          title: ws.stopped ? "Start the workspace first" : null,
          onclick: () => restartWorkspace(ws) }, "Restart"),
        h("button", { class: "btn btn-sm btn-danger", type: "button", disabled: busy, dataset: { focusKey: `ws:${ws.name}:delete` },
          onclick: () => deleteWorkspace(ws) }, "Delete"),
      )),
  );
  if (!expanded) return [main];
  return [main, h("tr", { class: "detail-row", id: detailId }, h("td", { colspan: "5" }, workspaceDetail(ws)))];
}

function renderWorkspaces() {
  const list = state.workspaces;
  show($("#workspaces-empty"), list.length === 0);
  show($("#workspaces-table"), list.length > 0);
  show($("#workspaces-legend"), list.length > 0);

  const want = list.reduce((n, ws) => n + (ws.stopped ? 0 : ws.replicas), 0);
  const ready = list.reduce((n, ws) => n + ws.readyReplicas, 0);
  const failing = list.filter((ws) => ws.phase === "Error").length;
  let summary = "";
  if (list.length > 0) {
    summary = `${plural(list.length, "workspace")}, ${ready} of ${plural(want, "pod")} ready.`;
    if (failing > 0) summary += ` ${failing} ${failing === 1 ? "needs" : "need"} attention.`;
  }
  const summaryEl = $("#workspaces-summary");
  if (summaryEl.textContent !== summary) summaryEl.textContent = summary;

  renderInto("workspaces", $("#workspaces-body"), [list, [...state.expanded], state.meta.workspaces.maxReplicas],
    () => list.flatMap(workspaceRows));
}

async function scaleWorkspace(ws, replicas) {
  await act(() => api("POST", `/api/v1/workspaces/${ws.name}/scale`, { replicas }),
    `Scaling ${ws.name} to ${plural(replicas, "pod")}`);
}

async function stopWorkspace(ws) {
  const { confirmed } = await confirmAction({
    title: `Stop ${ws.name}?`,
    text: `Its ${plural(ws.pods.length, "pod")} will be shut down and open SSH sessions end. Home and shared volumes are kept, and Start brings the pods back.`,
    action: "Stop workspace",
    danger: false,
  });
  if (confirmed) await act(() => api("POST", `/api/v1/workspaces/${ws.name}/stop`), `Stopping ${ws.name}`);
}

async function restartWorkspace(ws) {
  const { confirmed } = await confirmAction({
    title: `Restart ${ws.name}?`,
    text: "The pods are replaced one at a time. Open SSH sessions end; files in the home and shared volumes are kept.",
    action: "Restart workspace",
    danger: false,
  });
  if (confirmed) await act(() => api("POST", `/api/v1/workspaces/${ws.name}/restart`), `Restarting ${ws.name}`);
}

async function deleteWorkspace(ws) {
  const { confirmed, option } = await confirmAction({
    title: `Delete ${ws.name}?`,
    text: "The pods, their routes and their SSH host key are removed. Shared volumes are never deleted with a workspace.",
    action: "Delete workspace",
    option: "Also delete the home volumes (every file in the pods' home directories)",
  });
  if (!confirmed) return;
  state.expanded.delete(ws.name);
  await act(() => api("DELETE", `/api/v1/workspaces/${ws.name}?purge=${option}`),
    option ? `Deleted ${ws.name} and its home volumes` : `Deleted ${ws.name}; its home volumes are kept under Volumes`);
}

async function detachVolume(workspace, volume) {
  const { confirmed } = await confirmAction({
    title: `Detach ${volume} from ${workspace}?`,
    text: "The workspace's pods restart one at a time without the volume. The volume and its data are kept.",
    action: "Detach volume",
    danger: false,
  });
  if (confirmed) {
    await act(() => api("DELETE", `/api/v1/workspaces/${workspace}/volumes/${volume}`), `Detached ${volume} from ${workspace}`);
  }
}

// ---- create workspace ---------------------------------------------------------

function fillSelect(select, options, selected) {
  select.replaceChildren(...options.map(([value, label]) => h("option", { value, selected: value === selected }, label)));
}

function sizeOptions(candidates, max, selected) {
  const limit = bytes(max);
  const values = candidates.filter((c) => bytes(c) <= limit);
  if (!values.includes(selected)) values.push(selected);
  values.sort((a, b) => bytes(a) - bytes(b));
  return values.map((v) => [v, v]);
}

function openCreateWorkspace() {
  const dialog = $("#dlg-workspace");
  const w = state.meta.workspaces;
  $("form", dialog).reset();

  const images = w.images.length ? w.images : [w.defaultImage];
  fillSelect($("#ws-image"), images.map((i) => [i, i]), w.defaultImage);
  show($("#ws-image-field"), images.length > 1);

  const replicas = $("#ws-replicas");
  replicas.max = String(w.maxReplicas);
  replicas.value = String(w.defaults.replicas);

  const maxCPU = cpuMillis(w.limits.maxCPU);
  const cpus = ["250m", "500m", "1", "2", "4", "8", "16"].filter((c) => cpuMillis(c) <= maxCPU);
  if (!cpus.includes(w.defaults.cpu)) cpus.push(w.defaults.cpu);
  cpus.sort((a, b) => cpuMillis(a) - cpuMillis(b));
  fillSelect($("#ws-cpu"), cpus.map((c) => [c, cpuLabel(c)]), w.defaults.cpu);
  fillSelect($("#ws-memory"), sizeOptions(["256Mi", "512Mi", "1Gi", "2Gi", "4Gi", "8Gi", "16Gi", "32Gi"], w.limits.maxMemory, w.defaults.memory), w.defaults.memory);
  fillSelect($("#ws-home"), sizeOptions(["1Gi", "2Gi", "5Gi", "10Gi", "20Gi", "50Gi", "100Gi"], w.limits.maxVolumeSize, w.defaults.homeSize), w.defaults.homeSize);

  const shared = state.volumes.filter((v) => v.kind === "shared" && v.phase !== "Terminating");
  show($("#ws-volumes-none"), shared.length === 0);
  $("#ws-volumes").replaceChildren(...shared.map((v) => {
    const id = `ws-vol-${v.name}`;
    return h("div", { class: "grid grid-cols-1 items-center gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]", dataset: { volume: v.name } },
      h("label", { class: "check", for: id }, h("input", { type: "checkbox", id, dataset: { role: "attach" } }), h("span", {}, `${v.name} (${v.size})`)),
      h("input", { class: "input font-mono text-sm", type: "text", value: `/data/${v.name}`, "aria-label": `Mount path for ${v.name}`, dataset: { role: "path" }, spellcheck: "false", autocapitalize: "none" }),
      h("label", { class: "check" }, h("input", { type: "checkbox", dataset: { role: "readonly" } }), h("span", {}, "read-only")),
    );
  }));
  openDialog(dialog);
  $("#ws-name").focus();
}

function onCreateWorkspace(event) {
  event.preventDefault();
  const dialog = $("#dlg-workspace");
  const form = event.currentTarget;
  const name = form.elements.name.value.trim();
  if (!/^[a-z]([a-z0-9-]{0,22}[a-z0-9])?$/.test(name)) {
    dialogError(dialog, "Give the workspace a name of 1 to 24 lower case letters, digits or hyphens, starting with a letter.");
    $("#ws-name").focus();
    return;
  }
  const volumes = $$("#ws-volumes > div").filter((row) => $('[data-role="attach"]', row).checked).map((row) => ({
    name: row.dataset.volume,
    mountPath: $('[data-role="path"]', row).value.trim(),
    readOnly: $('[data-role="readonly"]', row).checked,
  }));
  const body = {
    name,
    image: form.elements.image.value,
    replicas: Number(form.elements.replicas.value),
    cpu: form.elements.cpu.value,
    memory: form.elements.memory.value,
    homeSize: form.elements.homeSize.value,
    volumes,
  };
  submitting(dialog, "Creating…", async () => {
    await api("POST", "/api/v1/workspaces", body);
    state.expanded.add(name);
    toast(`Created ${name}. Its pods are starting.`);
    await refresh();
  });
}

// ---- volumes ------------------------------------------------------------------

function volumeRow(v) {
  const typeText = v.kind === "home"
    ? (v.workspace ? `Home of ${v.id.replace(/^home-/, "")}` : "Home")
    : "Shared";
  const mounted = v.kind === "shared"
    ? (v.attachedTo.length
        ? h("div", { class: "flex flex-wrap gap-1.5" }, v.attachedTo.map((a) => h("span", { class: "chip" },
            h("span", {}, a.workspace, " at ", h("span", { class: "font-mono" }, a.mountPath), a.readOnly ? " (read-only)" : ""),
            h("button", { type: "button", "aria-label": `Detach ${v.name} from ${a.workspace}`, title: "Detach",
              dataset: { focusKey: `vol:${v.id}:detach:${a.workspace}` }, onclick: () => detachVolume(a.workspace, v.name) }, "×"))))
        : h("span", { class: "text-muted" }, "Not mounted"))
    : h("span", { class: v.inUse ? "" : "text-muted" }, v.inUse ? `${v.workspace} at ${state.meta.workspaces.homeDir}` : "Left over: its pod no longer exists");

  let statusNote = null;
  if (v.phase === "Pending") {
    statusNote = h("p", { class: "mt-1 text-xs text-muted" }, "Created when the first pod mounts it.");
  }
  return h("tr", {},
    h("th", { scope: "row", class: "font-semibold" }, v.kind === "shared" ? v.name : h("span", { class: "font-mono text-xs font-normal" }, v.name)),
    h("td", { "data-label": "Type" }, typeText),
    h("td", { "data-label": "Size" }, v.size),
    h("td", { "data-label": "Status" }, h("div", {}, statusPill(v.phase === "Bound" ? "Ready" : v.phase, v.phase), statusNote)),
    h("td", { "data-label": "Mounted in" }, mounted),
    h("td", { class: "cell-actions" },
      h("div", { class: "inline-flex flex-wrap gap-2 md:flex-nowrap" },
        v.kind === "shared"
          ? h("button", { class: "btn btn-sm", type: "button", disabled: v.phase === "Terminating" || state.workspaces.length === 0,
              title: state.workspaces.length === 0 ? "Create a workspace first" : null,
              dataset: { focusKey: `vol:${v.id}:attach` }, onclick: () => openAttach({ volume: v.name }) }, "Attach")
          : null,
        h("button", { class: "btn btn-sm btn-danger", type: "button", disabled: !v.deletable,
          title: v.deletable ? null : (v.kind === "shared" ? "Detach it from every workspace first" : "Delete or scale down the workspace first"),
          dataset: { focusKey: `vol:${v.id}:delete` }, onclick: () => deleteVolume(v) }, "Delete"),
      )),
  );
}

function renderVolumes() {
  const list = state.volumes;
  show($("#volumes-empty"), list.length === 0);
  show($("#volumes-table"), list.length > 0);
  renderInto("volumes", $("#volumes-body"), [list, state.workspaces.length], () => list.map(volumeRow));
}

async function deleteVolume(v) {
  const { confirmed } = await confirmAction({
    title: `Delete volume ${v.name}?`,
    text: "Every file on the volume is deleted permanently. This cannot be undone.",
    action: "Delete volume",
  });
  if (confirmed) await act(() => api("DELETE", `/api/v1/volumes/${v.id}`), `Deleted volume ${v.name}`);
}

function openCreateVolume() {
  const dialog = $("#dlg-volume");
  $("form", dialog).reset();
  fillSelect($("#vol-size"), sizeOptions(["1Gi", "2Gi", "5Gi", "10Gi", "20Gi", "50Gi", "100Gi"], state.meta.workspaces.limits.maxVolumeSize, "5Gi"), "5Gi");
  openDialog(dialog);
  $("#vol-name").focus();
}

function onCreateVolume(event) {
  event.preventDefault();
  const dialog = $("#dlg-volume");
  const form = event.currentTarget;
  const name = form.elements.name.value.trim();
  if (!/^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/.test(name)) {
    dialogError(dialog, "Give the volume a name of 1 to 40 lower case letters, digits or hyphens, starting with a letter.");
    $("#vol-name").focus();
    return;
  }
  submitting(dialog, "Creating…", async () => {
    await api("POST", "/api/v1/volumes", { name, size: form.elements.size.value, accessMode: form.elements.accessMode.value });
    toast(`Created volume ${name}`);
    await refresh();
  });
}

function openAttach({ workspace = "", volume = "" }) {
  const dialog = $("#dlg-attach");
  const shared = state.volumes.filter((v) => v.kind === "shared" && v.phase !== "Terminating");
  if (shared.length === 0) {
    toast("There are no shared volumes yet. Create one under Volumes first.", "error");
    return;
  }
  $("form", dialog).reset();
  fillSelect($("#attach-workspace"), state.workspaces.map((ws) => [ws.name, ws.name]), workspace || (state.workspaces[0] && state.workspaces[0].name));
  fillSelect($("#attach-volume"), shared.map((v) => [v.name, `${v.name} (${v.size})`]), volume || shared[0].name);
  $("#attach-path").value = "/data";
  openDialog(dialog);
}

function onAttach(event) {
  event.preventDefault();
  const dialog = $("#dlg-attach");
  const form = event.currentTarget;
  const workspace = form.elements.workspace.value;
  const body = { volume: form.elements.volume.value, mountPath: form.elements.mountPath.value.trim(), readOnly: form.elements.readOnly.checked };
  submitting(dialog, "Attaching…", async () => {
    await api("POST", `/api/v1/workspaces/${workspace}/volumes`, body);
    toast(`Attached ${body.volume} to ${workspace} at ${body.mountPath}`);
    await refresh();
  });
}

// ---- certificates -----------------------------------------------------------------

function certStatus(cert) {
  if (cert.status === "revoked") {
    return [statusPill("Revoked", "revoked"), h("p", { class: "mt-1 text-xs text-muted" }, `${ago(cert.revokedAt)}`)];
  }
  if (cert.status === "expired") {
    return [statusPill("Expired", "expired"), h("p", { class: "mt-1 text-xs text-muted" }, `${ago(cert.validBefore)}`)];
  }
  const left = secondsUntil(cert.validBefore);
  const soon = left < 3600;
  return [
    statusPill(soon ? "Expires soon" : "Active", soon ? "working" : "active"),
    h("p", { class: "mt-1 text-xs text-muted" }, `${span(left)} left`),
  ];
}

function certRow(cert) {
  const active = cert.status === "active";
  const access = cert.workspaces.length
    ? h("div", { class: "flex flex-wrap gap-1.5" }, cert.workspaces.map((w) => h("span", { class: "chip chip-plain" }, w)))
    : h("span", { class: "text-muted" }, active ? "No workspace yet" : "Nothing");
  return h("tr", {},
    h("th", { scope: "row" }, h("div", {},
      h("span", { class: "text-base font-semibold" }, cert.label),
      h("span", { class: "block text-xs text-muted" }, `Issued ${ago(cert.createdAt)}${cert.agentForwarding ? ", agent forwarding allowed" : ""}`))),
    h("td", { "data-label": "Status" }, h("div", {}, certStatus(cert))),
    h("td", { "data-label": "Key", class: "font-mono text-xs break-all" }, cert.fingerprint),
    h("td", { "data-label": "Can log in to" }, access),
    h("td", { class: "cell-actions" },
      h("div", { class: "inline-flex flex-wrap gap-2 md:flex-nowrap" },
        active ? h("button", { class: "btn btn-sm", type: "button", dataset: { focusKey: `cert:${cert.id}:assign` }, onclick: () => openAssign(cert) }, "Assign") : null,
        active ? h("button", { class: "btn btn-sm", type: "button", dataset: { focusKey: `cert:${cert.id}:download` },
          onclick: () => download(`podforge-${cert.label}-cert.pub`, cert.certificate + "\n") }, "Download") : null,
        h("button", { class: "btn btn-sm btn-danger", type: "button", dataset: { focusKey: `cert:${cert.id}:revoke` },
          onclick: () => revokeCert(cert) }, active ? "Revoke" : "Remove"),
      )),
  );
}

function renderCertificates() {
  const list = state.certificates;
  show($("#certificates-empty"), list.length === 0);
  show($("#certificates-table"), list.length > 0);
  renderInto("certificates", $("#certificates-body"), list, () => list.map(certRow));
}

async function revokeCert(cert) {
  if (cert.status !== "active") {
    await act(() => api("DELETE", `/api/v1/certificates/${cert.id}`), `Removed ${cert.label} from the list`);
    return;
  }
  const where = cert.workspaces.length ? cert.workspaces.join(", ") : "any workspace";
  const { confirmed } = await confirmAction({
    title: `Revoke ${cert.label}?`,
    text: `It can no longer log in to ${where}. Pods stop accepting it within a few seconds; sessions that are already open stay open until they end.`,
    action: "Revoke certificate",
  });
  if (confirmed) await act(() => api("DELETE", `/api/v1/certificates/${cert.id}`), `Revoked ${cert.label}`);
}

function workspaceChecks(container, selected) {
  container.replaceChildren(...state.workspaces.map((ws) => h("label", { class: "check" },
    h("input", { type: "checkbox", value: ws.name, checked: selected.includes(ws.name) }), h("span", {}, ws.name))));
}

function checkedValues(container) {
  return $$("input:checked", container).map((input) => input.value);
}

function openIssueCert() {
  const dialog = $("#dlg-cert");
  $("form", dialog).reset();
  const ssh = state.meta.ssh;
  const options = [3600, 8 * 3600, 24 * 3600, 3 * 86400, 7 * 86400, 30 * 86400].filter((s) => s <= ssh.maxTTLSeconds);
  if (!options.includes(ssh.defaultTTLSeconds)) options.push(ssh.defaultTTLSeconds);
  options.sort((a, b) => a - b);
  fillSelect($("#cert-ttl"), options.map((s) => [String(s), ttlLabel(s)]), String(ssh.defaultTTLSeconds));
  show($("#cert-workspaces-none"), state.workspaces.length === 0);
  workspaceChecks($("#cert-workspaces"), []);
  show($("#cert-key-field"), true);
  openDialog(dialog);
  $("#cert-label").focus();
}

function onIssueCert(event) {
  event.preventDefault();
  const dialog = $("#dlg-cert");
  const form = event.currentTarget;
  const label = form.elements.label.value.trim();
  const generate = form.elements.keySource.value === "generate";
  const publicKey = form.elements.publicKey.value.trim();
  if (!/^[A-Za-z0-9][A-Za-z0-9._@-]{0,47}$/.test(label)) {
    dialogError(dialog, "Give the certificate a label of letters, digits, '.', '_', '@' or '-', for example alice-laptop.");
    $("#cert-label").focus();
    return;
  }
  if (!generate && !publicKey) {
    dialogError(dialog, "Paste your public key, or choose to have a key pair generated.");
    $("#cert-key").focus();
    return;
  }
  const body = {
    label,
    ttlSeconds: Number(form.elements.ttlSeconds.value),
    workspaces: checkedValues($("#cert-workspaces")),
    agentForwarding: form.elements.agentForwarding.checked,
  };
  if (generate) body.generateKey = true;
  else body.publicKey = publicKey;
  submitting(dialog, "Issuing…", async () => {
    const issued = await api("POST", "/api/v1/certificates", body);
    await refresh();
    // Open the result after this dialog has closed.
    setTimeout(() => showIssued(issued), 0);
  });
}

function showIssued(issued) {
  const dialog = $("#dlg-issued");
  const cert = issued.certificate;
  const keyFile = `podforge-${cert.label}`;
  const certFile = `${keyFile}-cert.pub`;
  const where = cert.workspaces.length ? `can log in to ${cert.workspaces.join(", ")}` : "is not assigned to a workspace yet";
  $("#issued-summary").textContent = `${cert.label} is valid until ${dateTime(cert.validBefore)} and ${where}.`;
  $("#issued-cert-text").textContent = issued.certificateText;

  const hasKey = Boolean(issued.privateKey);
  state.issuedKeyPending = hasKey;
  show($("#issued-private"), hasKey);
  $("#issued-download-key").onclick = () => {
    download(keyFile, issued.privateKey);
    state.issuedKeyPending = false;
    $("#issued-close").textContent = "Done";
  };
  $("#issued-download-cert").onclick = () => download(certFile, issued.certificateText + "\n");
  $("#issued-close").textContent = "Done";

  const pod = cert.workspaces.length ? `${cert.workspaces[0]}-0` : "<pod>";
  const host = `${pod}.ssh.${state.meta.baseDomain}`;
  $("#issued-usage").textContent = hasKey
    ? [
        "# Move both downloaded files into ~/.ssh, then:",
        `chmod 600 ~/.ssh/${keyFile}`,
        `ssh -i ~/.ssh/${keyFile} ${host}`,
        "",
        "# ssh picks up the certificate because it sits next to the key as",
        `# ${certFile}. First time on this machine? Follow`,
        '# "Set up your SSH client" on the SSH certificates page.',
      ].join("\n")
    : [
        "# Put the certificate next to the key it was issued for, named <key>-cert.pub:",
        `mv ~/Downloads/${certFile} ~/.ssh/id_ed25519-cert.pub`,
        `ssh ${host}`,
        "",
        "# First time on this machine? Follow",
        '# "Set up your SSH client" on the SSH certificates page.',
      ].join("\n");
  dialog.showModal();
}

function onIssuedClose() {
  const dialog = $("#dlg-issued");
  if (state.issuedKeyPending) {
    // One more chance: the private key cannot be recovered after this.
    state.issuedKeyPending = false;
    $("#issued-close").textContent = "Close without downloading the key";
    $("#issued-download-key").focus();
    return;
  }
  dialog.close();
}

function openAssign(cert) {
  const dialog = $("#dlg-assign");
  dialog.dataset.cert = cert.id;
  $("#assign-summary").textContent = `${cert.label}, ${span(secondsUntil(cert.validBefore))} left`;
  workspaceChecks($("#assign-workspaces"), cert.workspaces);
  if (state.workspaces.length === 0) {
    toast("There are no workspaces to assign the certificate to yet.", "error");
    return;
  }
  openDialog(dialog);
}

function onAssign(event) {
  event.preventDefault();
  const dialog = $("#dlg-assign");
  const workspaces = checkedValues($("#assign-workspaces"));
  submitting(dialog, "Saving…", async () => {
    await api("PUT", `/api/v1/certificates/${dialog.dataset.cert}/workspaces`, { workspaces });
    toast(workspaces.length ? `Certificate can now log in to ${workspaces.join(", ")}` : "Certificate is no longer assigned to any workspace");
    await refresh();
  });
}

function renderConnectHelp() {
  const { ssh, external, baseDomain } = state.meta;
  $("#connect-known-hosts").textContent = ssh.knownHosts;
  $("#connect-config").textContent = [
    `Host ${ssh.hostPattern}`,
    `  User ${ssh.user}`,
    "  IdentityFile ~/.ssh/id_ed25519",
    "  CertificateFile ~/.ssh/id_ed25519-cert.pub",
    "  IdentitiesOnly yes",
    "  UserKnownHostsFile ~/.ssh/known_hosts_podforge",
    "  StrictHostKeyChecking yes",
    "  # TLS to the gateway picks the pod by host name; SSH runs inside it.",
    `  ProxyCommand sh -c 'openssl s_client -quiet -connect ${external.host}:${external.sshPort} -servername %h 2>/dev/null'`,
  ].join("\n");
  const example = state.workspaces.length ? `${state.workspaces[0].name}-0` : "demo-0";
  $("#connect-command").textContent = `ssh ${example}.ssh.${baseDomain}`;
}

// ---------------------------------------------------------------------------
// Navigation
// ---------------------------------------------------------------------------

function route() {
  const requested = location.hash.replace(/^#/, "");
  state.view = VIEWS.includes(requested) ? requested : "workspaces";
  for (const view of VIEWS) {
    show($(`#panel-${view}`), view === state.view);
    const link = $(`[data-nav="${view}"]`);
    if (view === state.view) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
  const titles = { workspaces: "Workspaces", volumes: "Volumes", certificates: "SSH certificates" };
  document.title = `${titles[state.view]} - podforge`;
  if (state.meta) renderConnectHelp();
}

// ---------------------------------------------------------------------------
// Boot
// ---------------------------------------------------------------------------

function wire() {
  $("#login-form").addEventListener("submit", onLogin);
  $("#logout").addEventListener("click", onLogout);
  window.addEventListener("hashchange", route);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && state.timer) refresh().catch(() => {});
  });

  $("#open-create-workspace").addEventListener("click", openCreateWorkspace);
  $("#open-create-volume").addEventListener("click", openCreateVolume);
  $("#open-issue-cert").addEventListener("click", openIssueCert);
  $("#dlg-workspace form").addEventListener("submit", onCreateWorkspace);
  $("#dlg-volume form").addEventListener("submit", onCreateVolume);
  $("#dlg-attach form").addEventListener("submit", onAttach);
  $("#dlg-cert form").addEventListener("submit", onIssueCert);
  $("#dlg-assign form").addEventListener("submit", onAssign);
  $("#issued-close").addEventListener("click", onIssuedClose);
  // Escape must not silently discard a private key that was never downloaded.
  $("#dlg-issued").addEventListener("cancel", (event) => {
    if (state.issuedKeyPending) {
      event.preventDefault();
      onIssuedClose();
    }
  });
  $("#dlg-issued").addEventListener("close", () => {
    $("#issued-cert-text").textContent = "";
    $("#issued-usage").textContent = "";
    $("#issued-download-key").onclick = null;
    state.issuedKeyPending = false;
  });
  for (const radio of $$('#dlg-cert input[name="keySource"]')) {
    radio.addEventListener("change", () => show($("#cert-key-field"), $('#dlg-cert input[name="keySource"]:checked').value === "paste"));
  }

  document.addEventListener("click", (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;
    const closer = target.closest("[data-close]");
    if (closer) {
      closer.closest("dialog").close();
      return;
    }
    const copier = target.closest("[data-copy]");
    if (copier) {
      copyText($(copier.dataset.copy).textContent, "Copied");
      return;
    }
    if (target.closest('[data-action="open-create-workspace"]')) openCreateWorkspace();
  });
}

async function boot() {
  wire();
  try {
    const session = await api("GET", "/api/v1/session");
    if (session.authenticated) await showApp();
    else showLogin();
  } catch (err) {
    showLogin(err.message);
  }
}

boot();
