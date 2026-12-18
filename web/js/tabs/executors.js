/**
 * AI executors: auto-registration, auth command/config, live status and
 * offline/token actions. Loaded from the AI Tasks tab.
 */

import { api } from "../core/api.js";
import { copyValue } from "../core/clipboard.js";
import {
  askConfirm,
  badge,
  closeDialog,
  el,
  fillTable,
  fillTableMessage,
  openDialog,
  smallButton,
  wrapButtons,
} from "../core/dom.js";
import { fmtTime } from "../core/format.js";
import { clearNotice, notifyError, notifyInfo } from "../core/notice.js";

const state = { executors: [], enrollment: null, authExecutor: null };

function statusBadge(executor) {
  const meta = {
    idle: ["idle", "on"],
    busy: ["busy", "status-1"],
    offline: ["offline", "off"],
    disabled: ["disabled", "off"],
  }[executor.status] || ["unknown", "off"];
  return badge(meta[0], meta[1]);
}

function configText(config) {
  return JSON.stringify(config || {}, null, 2);
}

async function loadExecutorAdapters() {
  const data = await api("/admin/ai-executors/adapters");
  const adapters = Array.isArray(data.data) ? data.data : [];
  if (adapters.length === 0) throw new Error("No executor adapters are enabled");
  return adapters;
}

function setAdapterOptions(select, adapters, selected = "") {
  const options = [...adapters];
  if (selected && !options.includes(selected)) options.unshift(selected);
  select.replaceChildren(...options.map((adapter) => {
    const option = document.createElement("option");
    option.value = adapter;
    option.textContent = adapter;
    return option;
  }));
  select.value = selected || (options.includes("opencode") ? "opencode" : options[0]);
}

function icon(name) {
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.classList.add("ai-icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS("http://www.w3.org/2000/svg", "use");
  use.setAttribute("href", `#feather-${name}`);
  svg.appendChild(use);
  return svg;
}

function iconButton(label, iconName, onClick) {
  const button = smallButton("", onClick, "secondary");
  button.classList.add("executor-action-icon");
  button.setAttribute("aria-label", label);
  button.title = label;
  button.appendChild(icon(iconName));
  return button;
}

function addMenuIcon(button, iconName) {
  button.classList.add("executor-menu-action");
  button.prepend(icon(iconName));
  return button;
}

function executorActions(executor) {
  const more = document.createElement("details");
  more.className = "executor-more";

  const summary = document.createElement("summary");
  summary.className = "secondary small admin-only executor-action-icon";
  summary.setAttribute("aria-label", "More executor actions");
  summary.title = "More executor actions";
  summary.appendChild(icon("more-horizontal"));

  const menu = document.createElement("span");
  menu.className = "executor-more-menu";
  menu.append(
    addMenuIcon(smallButton(executor.enabled ? "Offline" : "Online", () => toggleExecutor(executor), "secondary"), "power"),
    addMenuIcon(smallButton("Reset token", () => resetToken(executor), "secondary"), "refresh-cw"),
    addMenuIcon(smallButton("Delete", () => deleteExecutor(executor), "danger"), "trash-2"),
  );
  more.append(summary, menu);
  more.addEventListener("click", (event) => {
    if (event.target.closest("button")) more.open = false;
  });

  const auth = iconButton("Auth", "key", () => showAuth(executor));
  const edit = iconButton("Edit", "edit-2", () => openEdit(executor));
  const actions = wrapButtons(auth, edit, more);
  actions.classList.add("executor-actions");
  return actions;
}

function dateToExpiry(value) {
  if (!value) return 0;
  const [year, month, day] = value.split("-").map(Number);
  if (!year || !month || !day) return 0;
  return new Date(year, month - 1, day, 23, 59, 59, 999).getTime();
}

function expiryToDate(value) {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  const pad = (n) => String(n).padStart(2, "0");
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function fillAuth(auth) {
  el("aiExecutorAuthModel").value = auth?.config?.model || "";
  el("aiExecutorAuthCommand").value = auth?.command || "";
  el("aiExecutorAuthConfig").value = configText(auth?.config);
}

function fillEnrollment(data) {
  state.enrollment = data;
  const enrollment = data.enrollment || {};
  el("aiEnrollmentToken").value = enrollment.token || "";
  el("aiEnrollmentExpires").value = expiryToDate(enrollment.expires_at);
  el("aiEnrollmentModel").value = data.auth?.config?.model || "";
  el("aiEnrollmentPath").value = data.auth?.config_path || "/etc/relay-executor/executor.json";
  el("aiEnrollmentCommand").value = data.auth?.command || "";
  el("aiEnrollmentConfig").value = configText(data.auth?.config);
}

async function loadEnrollment(show = false) {
  const path = el("aiEnrollmentPath").value.trim() || "/etc/relay-executor/executor.json";
  const model = el("aiEnrollmentModel").value.trim();
  const params = new URLSearchParams({ path });
  if (model) params.set("model", model);
  const data = await api(`/admin/ai-executors/enrollment?${params.toString()}`);
  fillEnrollment(data);
  if (show) openDialog("aiEnrollmentDialog");
}

export async function fetchExecutors() {
  const data = await api("/admin/ai-executors");
  state.executors = data.data;
  return state.executors;
}

export async function loadExecutors() {
  try {
    state.executors = await fetchExecutors();
    fillTable(
      "aiExecutorsTable",
      state.executors.map((executor) => [
        executor.id,
        executor.name,
        executor.group_name,
        executor.adapter,
        executor.model || "-",
        executor.transport,
        statusBadge(executor),
        executor.current_task_id ? String(executor.current_task_id) : "-",
        executor.last_seen_at ? fmtTime(executor.last_seen_at) : "-",
        executorActions(executor),
      ]),
    );
    return state.executors;
  } catch (e) {
    fillTableMessage("aiExecutorsTable", `Failed to load: ${e.message}`, { error: true });
    return [];
  }
}

async function showAuth(executor) {
  try {
    const path = executor.config_path || "/etc/relay-executor/executor.json";
    const model = executor.model || "";
    const params = new URLSearchParams({ path });
    if (model) params.set("model", model);
    const auth = await api(`/admin/ai-executors/${executor.id}/auth?${params.toString()}`);
    state.authExecutor = executor;
    el("aiExecutorAuthTitle").textContent = `Auth: ${executor.name}`;
    fillAuth(auth);
    openDialog("aiExecutorAuthDialog");
  } catch (e) {
    notifyError(e.message);
  }
}

async function openCreateExecutor() {
  let adapters;
  try {
    adapters = await loadExecutorAdapters();
  } catch (e) {
    notifyError(e.message);
    return;
  }
  const form = el("aiExecutorCreateForm");
  form.reset();
  form.elements.group.value = "default";
  setAdapterOptions(form.elements.adapter, adapters);
  form.elements.transport.value = "h2";
  form.elements.pollIntervalMs.value = "5000";
  form.elements.maxConcurrency.value = "1";
  form.elements.model.value = "";
  clearNotice(form);
  openDialog("aiExecutorCreateDialog");
}

async function submitCreateExecutor(event) {
  event.preventDefault();
  const form = event.target;
  clearNotice(form);
  const model = form.elements.model.value.trim();
  const query = model ? `?model=${encodeURIComponent(model)}` : "";
  try {
    const data = await api(`/admin/ai-executors${query}`, {
      method: "POST",
      body: JSON.stringify({
        name: form.elements.name.value.trim(),
        group: form.elements.group.value.trim() || "default",
        adapter: form.elements.adapter.value,
        model: model,
        transport: form.elements.transport.value,
        pollIntervalMs: Number(form.elements.pollIntervalMs.value) || 5000,
        maxConcurrency: Number(form.elements.maxConcurrency.value) || 1,
      }),
    });
    closeDialog("aiExecutorCreateDialog");
    await loadExecutors();
    el("aiExecutorAuthModel").value = model;
    state.authExecutor = data.executor;
    el("aiExecutorAuthTitle").textContent = `New token: ${data.executor.name}`;
    fillAuth(data.auth);
    openDialog("aiExecutorAuthDialog");
    notifyInfo("Executor token created; copy the auth command");
  } catch (e) {
    notifyError(e.message, { form });
  }
}

async function openEdit(executor) {
  let adapters;
  try {
    adapters = await loadExecutorAdapters();
  } catch (e) {
    notifyError(e.message);
    return;
  }
  const form = el("aiExecutorForm");
  form.reset();
  form.dataset.id = String(executor.id);
  el("aiExecutorDialogTitle").textContent = `Edit executor ${executor.name}`;
  form.elements.name.value = executor.name;
  form.elements.group.value = executor.group_name;
  form.elements.model.value = executor.model || "";
  form.elements.expiresAt.value = expiryToDate(executor.expires_at);
  form.elements.configPath.value = executor.config_path || "/etc/relay-executor/executor.json";
  form.elements.stateFile.value = executor.state_file || "/var/lib/relay-executor/state.json";
  setAdapterOptions(form.elements.adapter, adapters, executor.adapter);
  form.elements.transport.value = executor.transport;
  form.elements.pollIntervalMs.value = String(executor.poll_interval_ms);
  form.elements.maxConcurrency.value = String(executor.max_concurrency);
  clearNotice(form);
  openDialog("aiExecutorDialog");
}

async function submitEdit(event) {
  event.preventDefault();
  const form = event.target;
  const id = form.dataset.id;
  clearNotice(form);
  try {
    await api(`/admin/ai-executors/${id}`, {
      method: "PUT",
      body: JSON.stringify({
        name: form.elements.name.value.trim(),
        group: form.elements.group.value.trim(),
        adapter: form.elements.adapter.value,
        model: form.elements.model.value.trim(),
        expiresAt: dateToExpiry(form.elements.expiresAt.value),
        configPath: form.elements.configPath.value.trim(),
        stateFile: form.elements.stateFile.value.trim(),
        transport: form.elements.transport.value,
        pollIntervalMs: Number(form.elements.pollIntervalMs.value) || 5000,
        maxConcurrency: Number(form.elements.maxConcurrency.value) || 1,
      }),
    });
    closeDialog("aiExecutorDialog");
    await loadExecutors();
    notifyInfo("Executor saved");
  } catch (e) {
    notifyError(e.message, { form });
  }
}

async function toggleExecutor(executor) {
  const action = executor.enabled ? "offline" : "online";
  try {
    await api(`/admin/ai-executors/${executor.id}/${action}`, { method: "POST" });
    await loadExecutors();
    notifyInfo(`Executor ${action}`);
  } catch (e) {
    notifyError(e.message);
  }
}

function resetToken(executor) {
  askConfirm({
    title: `Reset token for ${executor.name}?`,
    message: "The executor connection is closed and the old token stops working immediately. Copy the new auth command and restart the executor.",
    confirmLabel: "Reset token",
    action: async () => {
      const model = el("aiExecutorAuthModel").value.trim() || el("aiEnrollmentModel").value.trim();
      const query = model ? `?model=${encodeURIComponent(model)}` : "";
      const data = await api(`/admin/ai-executors/${executor.id}/token/reset${query}`, { method: "POST" });
      await loadExecutors();
      el("aiExecutorAuthTitle").textContent = `New auth: ${executor.name}`;
      state.authExecutor = executor;
      fillAuth(data.auth);
      openDialog("aiExecutorAuthDialog");
      notifyInfo("Token reset; copy the new auth command");
    },
  });
}

function deleteExecutor(executor) {
  askConfirm({
    title: `Delete executor ${executor.name}?`,
    message: "Running executions are rejected unless you force-delete. Prefer Offline when you only want to stop scheduling.",
    confirmLabel: "Delete",
    action: async () => {
      await api(`/admin/ai-executors/${executor.id}`, { method: "DELETE" });
      await loadExecutors();
      notifyInfo("Executor deleted");
    },
  });
}

async function saveEnrollmentExpiry() {
  try {
    const expiresAt = dateToExpiry(el("aiEnrollmentExpires").value);
    const data = await api("/admin/ai-executors/enrollment", {
      method: "PUT",
      body: JSON.stringify({ expiresAt }),
    });
    fillEnrollment(data);
    notifyInfo("Enrollment expiry saved");
  } catch (e) {
    notifyError(e.message);
  }
}

function rotateEnrollment() {
  askConfirm({
    title: "Rotate enrollment token?",
    message: "Existing executors keep their own tokens. Only new registrations use the new token.",
    confirmLabel: "Rotate",
    action: async () => {
      const expiresAt = dateToExpiry(el("aiEnrollmentExpires").value);
      const data = await api("/admin/ai-executors/enrollment/rotate", {
        method: "POST",
        body: JSON.stringify({ expiresAt }),
      });
      fillEnrollment(data);
      notifyInfo("Enrollment token rotated");
    },
  });
}

export function initExecutors() {
  el("aiExecutorEnrollmentBtn").onclick = () => loadEnrollment(true).catch((e) => notifyError(e.message));
  el("aiExecutorCreateBtn").onclick = openCreateExecutor;
  el("aiExecutorCreateCancel").onclick = () => closeDialog("aiExecutorCreateDialog");
  el("aiExecutorCreateForm").onsubmit = submitCreateExecutor;
  el("aiEnrollmentClose").onclick = () => closeDialog("aiEnrollmentDialog");
  el("aiEnrollmentSaveExpiry").onclick = () => saveEnrollmentExpiry().catch((e) => notifyError(e.message));
  el("aiEnrollmentRotate").onclick = rotateEnrollment;
  el("aiEnrollmentCopyCommand").onclick = () =>
    copyValue(el("aiEnrollmentCommand").value, () => notifyInfo("Enrollment command copied"));
  el("aiEnrollmentCopyConfig").onclick = () =>
    copyValue(el("aiEnrollmentConfig").value, () => notifyInfo("Executor config copied"));
  el("aiEnrollmentPath").onchange = () => loadEnrollment(false).catch((e) => notifyError(e.message));
  el("aiEnrollmentModel").onchange = () => loadEnrollment(false).catch((e) => notifyError(e.message));
  el("aiExecutorAuthModel").onchange = () => {
    if (state.authExecutor) showAuth(state.authExecutor);
  };

  el("aiExecutorAuthClose").onclick = () => closeDialog("aiExecutorAuthDialog");
  el("aiExecutorAuthCopyCommand").onclick = () =>
    copyValue(el("aiExecutorAuthCommand").value, () => notifyInfo("Auth command copied"));
  el("aiExecutorAuthCopyConfig").onclick = () =>
    copyValue(el("aiExecutorAuthConfig").value, () => notifyInfo("Executor config copied"));

  el("aiExecutorDialogCancel").onclick = () => closeDialog("aiExecutorDialog");
  el("aiExecutorForm").onsubmit = submitEdit;
}
