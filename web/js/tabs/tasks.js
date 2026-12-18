/**
 * AI Tasks tab: projects come first. Opening a project's Details slides out a
 * drawer with that project's task list; task details open from the drawer.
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
  wrapButtons,
} from "../core/dom.js";
import { fmtTime } from "../core/format.js";
import { clearNotice, notifyError, notifyInfo } from "../core/notice.js";
import { fetchExecutors } from "./executors.js";

const STATUS = {
  0: { label: "init", className: "status-0" },
  1: { label: "running", className: "status-1" },
  2: { label: "finished", className: "status-2" },
  3: { label: "discarded", className: "status-3" },
  4: { label: "failed", className: "status-4" },
};

const state = {
  projects: [],
  tasks: [],
  executors: [],
  currentProject: null,
  detail: null,
};

function statusBadge(status, queued = false) {
  if (status === 0) {
    return badge(queued ? "0 - queued" : "0 - draft", queued ? "status-1" : "status-0");
  }
  const meta = STATUS[status] ?? { label: "unknown", className: "status-3" };
  return badge(`${status} - ${meta.label}`, meta.className);
}

function taskActionButton(label, iconName, onClick, className = "small") {
  const button = document.createElement("button");
  button.type = "button";
  button.className = `${className} task-action-icon`;
  button.setAttribute("aria-label", label);
  button.title = label;
  button.onclick = onClick;
  const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
  svg.classList.add("ai-icon");
  svg.setAttribute("aria-hidden", "true");
  const use = document.createElementNS("http://www.w3.org/2000/svg", "use");
  use.setAttribute("href", `#feather-${iconName}`);
  svg.appendChild(use);
  button.appendChild(svg);
  return button;
}

function fillTaskExecutorSelect(selected = "") {
  const select = el("aiTaskExecutorSelect");
  select.innerHTML = "";
  const any = document.createElement("option");
  any.value = "";
  any.textContent = "Any online executor in group";
  select.appendChild(any);
  for (const executor of state.executors) {
    const option = document.createElement("option");
    option.value = String(executor.id);
    option.textContent = `${executor.name} (${executor.group_name}, ${executor.status})`;
    option.dataset.group = executor.group_name;
    select.appendChild(option);
  }
  if (selected) select.value = String(selected);
}

function syncExecutorGroupFromSelect() {
  const select = el("aiTaskExecutorSelect");
  const selected = select.selectedOptions[0];
  if (selected?.dataset.group) {
    el("aiTaskForm").elements.executorGroup.value = selected.dataset.group;
  }
}

function fillTaskProjectSelect(selected = "", includeDisabled = false) {
  const select = el("aiTaskProjectSelect");
  select.innerHTML = "";
  const projects = includeDisabled ? state.projects : state.projects.filter((project) => project.enabled);
  for (const project of projects) {
    const option = document.createElement("option");
    option.value = String(project.id);
    option.textContent = `${project.code} - ${project.name}`;
    select.appendChild(option);
  }
  if (selected) select.value = String(selected);
  if (select.options.length === 0) {
    const option = document.createElement("option");
    option.value = "";
    option.textContent = "No enabled projects";
    option.disabled = true;
    option.selected = true;
    select.appendChild(option);
  }
}

/** Default executor group configured on a project, falling back to "default". */
function projectDefaultGroup(projectId) {
  const project = state.projects.find((item) => String(item.id) === String(projectId));
  return project?.default_executor_group || "default";
}

/** On create, changing the project brings its default group into the form. */
function syncTaskGroupFromProject() {
  const form = el("aiTaskForm");
  if (form.dataset.mode === "edit") return;
  form.elements.executorGroup.value = projectDefaultGroup(form.elements.projectId.value);
  form.elements.executorId.value = "";
}

function projectPayload(form) {
  return {
    code: form.elements.code.value.trim(),
    name: form.elements.name.value.trim(),
    workdir: form.elements.workdir.value.trim(),
    defaultExecutorGroup: form.elements.defaultExecutorGroup.value.trim() || "default",
    description: form.elements.description.value.trim(),
    promptTemplate: form.elements.promptTemplate.value,
    verifyPromptTemplate: form.elements.verifyPromptTemplate.value,
    enabled: form.elements.enabled.checked,
  };
}

/** Main tab loader: projects only. */
export async function loadTasks() {
  try {
    const data = await api("/admin/ai-projects");
    state.projects = data.data;
    try {
      state.executors = await fetchExecutors();
    } catch {
      // Keep the previously loaded executor list; the project table below is
      // still useful and the Executors tab reports its own errors.
    }
    fillTable(
      "aiProjectsTable",
      state.projects.map((project) => [
        project.id,
        project.code,
        project.name,
        project.workdir,
        project.default_executor_group || "default",
        badge(project.enabled ? "ON" : "OFF", project.enabled ? "on" : "off"),
        String(project.task_count),
        fmtTime(project.updated_at),
        wrapButtons(
          taskActionButton("Details", "folder-open", () => openTaskDrawer(project), "secondary small"),
          taskActionButton("Edit", "edit-2", () => openProjectDialog("edit", project), "secondary small admin-only"),
          taskActionButton("Delete", "trash-2", () =>
            askConfirm({
              title: `Delete project '${project.code}'?`,
              message: "This permanently deletes the project, all of its tasks, and their execution records. This cannot be undone.",
              action: async () => {
                await api(`/admin/ai-projects/${project.id}`, { method: "DELETE" });
                if (state.currentProject?.id === project.id) {
                  closeDialog("aiTaskDrawer");
                  state.currentProject = null;
                }
                await loadTasks();
              },
            }),
            "danger small admin-only",
          ),
        ),
      ]),
    );
    if (state.currentProject) {
      const current = state.projects.find((project) => project.id === state.currentProject.id);
      if (current) {
        state.currentProject = current;
        updateDrawerHeader();
      } else {
        closeDialog("aiTaskDrawer");
        state.currentProject = null;
      }
    }
  } catch (e) {
    fillTableMessage("aiProjectsTable", `Failed to load: ${e.message}`, { error: true });
  }
}

function openProjectDialog(mode, project) {
  const form = el("aiProjectForm");
  form.reset();
  form.dataset.id = project ? String(project.id) : "";
  form.elements.enabled.checked = true;
  form.elements.defaultExecutorGroup.value = "default";
  el("aiProjectDialogTitle").textContent = mode === "edit" && project ? `Edit project ${project.code}` : "New AI project";
  el("aiProjectSubmit").querySelector(".btn-label").textContent = mode === "edit" ? "Save" : "Create";
  if (mode === "edit" && project) {
    form.elements.code.value = project.code;
    form.elements.name.value = project.name;
    form.elements.workdir.value = project.workdir;
    form.elements.defaultExecutorGroup.value = project.default_executor_group || "default";
    form.elements.description.value = project.description || "";
    form.elements.promptTemplate.value = project.prompt_template || "";
    form.elements.verifyPromptTemplate.value = project.verify_prompt_template || "";
    form.elements.enabled.checked = Boolean(project.enabled);
  }
  clearNotice(form);
  openDialog("aiProjectDialog");
}

async function submitProject(event) {
  event.preventDefault();
  const form = event.target;
  clearNotice(form);
  const id = form.dataset.id;
  try {
    const saved = id
      ? await api(`/admin/ai-projects/${id}`, { method: "PUT", body: JSON.stringify(projectPayload(form)) })
      : await api("/admin/ai-projects", { method: "POST", body: JSON.stringify(projectPayload(form)) });
    closeDialog("aiProjectDialog");
    if (state.currentProject?.id === saved.id) {
      state.currentProject = saved;
      updateDrawerHeader();
    }
    await loadTasks();
    notifyInfo("Project saved");
  } catch (e) {
    notifyError(e.message, { form });
  }
}

function updateDrawerHeader() {
  const project = state.currentProject;
  el("aiTaskDrawerTitle").textContent = project ? `${project.code} - ${project.name}` : "Project tasks";
  el("aiTaskDrawerMeta").textContent = project
    ? `${project.workdir} · ${project.task_count} tasks · group ${project.default_executor_group || "default"} · ${project.enabled ? "enabled" : "disabled"}`
    : "";
  el("aiTaskDrawerCreate").disabled = !project || !project.enabled;
}

async function openTaskDrawer(project) {
  state.currentProject = project;
  el("aiTaskStatusFilter").value = "";
  el("aiTaskSearch").value = "";
  setDrawerFullscreen(false);
  updateDrawerHeader();
  openDialog("aiTaskDrawer");
  await loadProjectTasks();
}

function setDrawerFullscreen(active) {
  const drawer = el("aiTaskDrawer");
  const button = el("aiTaskDrawerFullscreen");
  drawer.classList.toggle("is-fullscreen", active);
  button.setAttribute("aria-pressed", String(active));
  const label = active ? "Exit fullscreen" : "Fullscreen";
  button.setAttribute("aria-label", label);
  button.setAttribute("title", label);
}

function toggleDrawerFullscreen() {
  const drawer = el("aiTaskDrawer");
  setDrawerFullscreen(!drawer.classList.contains("is-fullscreen"));
}

function setTaskDetailFullscreen(active) {
  const dialog = el("aiTaskDetailDialog");
  const button = el("aiTaskDetailFullscreen");
  dialog.classList.toggle("is-fullscreen", active);
  button.setAttribute("aria-pressed", String(active));
  const label = active ? "Exit fullscreen" : "Fullscreen";
  button.setAttribute("aria-label", label);
  button.setAttribute("title", label);
}

function toggleTaskDetailFullscreen() {
  const dialog = el("aiTaskDetailDialog");
  setTaskDetailFullscreen(!dialog.classList.contains("is-fullscreen"));
}

function taskFilterParams() {
  const params = new URLSearchParams();
  if (state.currentProject) params.set("projectId", String(state.currentProject.id));
  const status = el("aiTaskStatusFilter").value;
  const q = el("aiTaskSearch").value.trim();
  if (status) params.set("status", status);
  if (q) params.set("q", q);
  return params;
}

async function loadProjectTasks() {
  if (!state.currentProject) return;
  try {
    const data = await api(`/admin/ai-tasks?${taskFilterParams().toString()}`);
    state.tasks = data.data;
    fillTable(
      "aiTasksTable",
      state.tasks.map((task) => [
        task.prefix,
        task.title,
        statusBadge(task.status, task.queued),
        task.executor_group || "default",
        task.executor_id
          ? (state.executors.find((executor) => executor.id === task.executor_id)?.name || `#${task.executor_id}`)
          : "-",
        task.score === null ? "-" : String(task.score),
        String(task.run_count),
        fmtTime(task.updated_at),
        wrapButtons(
          taskActionButton("View", "eye", () => openTaskDetail(task.id), "secondary small"),
          ...(task.status === 0 && !task.queued
            ? [taskActionButton("Queue", "send", () => queueTask(task), "small admin-only")]
            : []),
          taskActionButton("Edit", "edit-2", () => openTaskDialog("edit", task), "secondary small admin-only"),
          ...(task.status === 3
            ? [
                taskActionButton("Delete", "trash-2", () =>
                  askConfirm({
                    title: `Delete task '${task.prefix}' permanently?`,
                    message: "This permanently removes the task and all of its records and execution history. A running execution must be cancelled first.",
                    confirmLabel: "Delete permanently",
                    action: async () => {
                      await api(`/admin/ai-tasks/${task.id}/delete`, { method: "DELETE" });
                      if (state.detail?.id === task.id) {
                        closeDialog("aiTaskDetailDialog");
                        state.detail = null;
                      }
                      await loadProjectTasks();
                      await loadTasks();
                    },
                  }),
                  "danger small admin-only",
                ),
              ]
            : [
                taskActionButton("Discard", "slash", () =>
                  askConfirm({
                    title: `Discard task '${task.prefix}'?`,
                    message: "The task keeps its history but AI callbacks start returning 409.",
                    confirmLabel: "Discard",
                    action: async () => {
                      await api(`/admin/ai-tasks/${task.id}`, { method: "DELETE" });
                      await loadProjectTasks();
                      await loadTasks();
                    },
                  }),
                  "danger small admin-only",
                ),
              ]),
        ),
      ]),
    );
  } catch (e) {
    fillTableMessage("aiTasksTable", `Failed to load: ${e.message}`, { error: true });
  }
}

function openTaskDialog(mode, task) {
  const form = el("aiTaskForm");
  form.reset();
  form.dataset.id = task ? String(task.id) : "";
  form.dataset.mode = mode;
  form.elements.priority.value = "100";
  el("aiTaskDialogTitle").textContent = mode === "edit" && task ? `Edit ${task.prefix}` : "New AI task";
  el("aiTaskDialogSubmit").querySelector(".btn-label").textContent = mode === "edit" ? "Save" : "Create";

  const preferred = task?.project_id ?? state.currentProject?.id ?? state.projects.find((project) => project.enabled)?.id ?? "";
  fillTaskProjectSelect(preferred, mode === "edit");
  fillTaskExecutorSelect(task?.executor_id ?? "");
  form.elements.projectId.disabled = mode === "edit";
  form.elements.executorGroup.value =
    mode === "edit" && task ? task.executor_group || "default" : projectDefaultGroup(form.elements.projectId.value);
  if (mode === "edit" && task) {
    form.elements.title.value = task.title;
    form.elements.content.value = task.content;
    form.elements.priority.value = String(task.priority);
  }
  openDialog("aiTaskDialog");
}

async function submitTask(event) {
  event.preventDefault();
  const form = event.target;
  clearNotice(form);
  const mode = form.dataset.mode;
  const id = form.dataset.id;
  const body = {
    title: form.elements.title.value.trim(),
    content: form.elements.content.value.trim(),
    priority: Number(form.elements.priority.value) || 100,
    executorGroup: form.elements.executorGroup.value.trim() || "default",
    executorId: form.elements.executorId.value ? Number(form.elements.executorId.value) : null,
  };
  if (mode !== "edit") {
    body.projectId = Number(form.elements.projectId.value);
    if (!body.projectId) {
      notifyError("Choose a project first.", { form });
      return;
    }
  }
  try {
    let created = null;
    let taskId = Number(id);
    if (mode === "edit") {
      await api(`/admin/ai-tasks/${id}`, { method: "PUT", body: JSON.stringify(body) });
    } else {
      created = await api("/admin/ai-tasks", { method: "POST", body: JSON.stringify(body) });
      taskId = created.task.id;
    }
    closeDialog("aiTaskDialog");
    await loadTasks();
    if (state.currentProject) await loadProjectTasks();
    await openTaskDetail(taskId);
    if (created) {
      el("aiTaskPromptPreview").value = created.prompt;
      copyValue(created.prompt, () => notifyInfo("Task created; execution prompt copied"));
    }
  } catch (e) {
    notifyError(e.message, { form });
  }
}

async function openTaskDetail(id) {
  try {
    const [task, runs, executions] = await Promise.all([
      api(`/admin/ai-tasks/${id}`),
      api(`/admin/ai-tasks/${id}/runs?limit=100`),
      api(`/admin/ai-tasks/${id}/executions?limit=50`),
    ]);
    state.detail = task;
    renderTaskDetail(task, runs.data, executions.data);
    el("aiTaskPromptPreview").value = "";
    const form = el("aiTaskCommentForm");
    form.reset();
    clearNotice(form);
    setTaskDetailFullscreen(false);
    openDialog("aiTaskDetailDialog");
  } catch (e) {
    notifyError(e.message);
  }
}

/**
 * Re-fetch the open task, its records and its executions without closing the
 * dialog, so the latest executor output can be inspected in place.
 */
async function refreshTaskDetail() {
  if (!state.detail) return;
  const id = state.detail.id;
  const button = el("aiTaskDetailRefresh");
  button.disabled = true;
  try {
    const [task, runs, executions] = await Promise.all([
      api(`/admin/ai-tasks/${id}`),
      api(`/admin/ai-tasks/${id}/runs?limit=100`),
      api(`/admin/ai-tasks/${id}/executions?limit=50`),
    ]);
    // The dialog may have been closed or switched to another task meanwhile.
    if (state.detail?.id !== id) return;
    state.detail = task;
    renderTaskDetail(task, runs.data, executions.data);
    await loadProjectTasks();
    notifyInfo("Task refreshed");
  } catch (e) {
    notifyError(e.message);
  } finally {
    button.disabled = false;
  }
}

function renderTaskDetail(task, runs, executions = []) {
  el("aiTaskDetailTitle").textContent = `${task.prefix} ${task.title}`;
  el("aiTaskDetailPrefix").textContent = task.prefix;
  el("aiTaskDetailProject").textContent = task.project_code;
  el("aiTaskDetailStatus").replaceChildren(statusBadge(task.status, task.queued));
  el("aiTaskDetailQueued").textContent = task.queued ? "yes" : "no";
  el("aiTaskQueue").disabled = !(task.status === 0 && !task.queued);
  el("aiTaskDetailGroup").textContent = task.executor_group || "default";
  el("aiTaskDetailExecutor").textContent = task.executor_id
    ? (state.executors.find((executor) => executor.id === task.executor_id)?.name || `#${task.executor_id}`)
    : "any";
  el("aiTaskDetailSession").textContent = task.session_id || "-";
  el("aiTaskDetailScore").textContent = task.score === null ? "-" : String(task.score);
  el("aiTaskDetailToken").textContent = `${task.token_prefix}...`;
  el("aiTaskDetailUpdated").textContent = fmtTime(task.updated_at);
  el("aiTaskDetailContent").textContent = task.content;
  el("aiTaskDetailResult").value = task.last_result || "";
  el("aiTaskCopyResult").disabled = !task.last_result;
  renderRuns(runs);
  renderExecutions(executions);
}

function renderExecutions(executions) {
  const host = el("aiTaskExecutions");
  host.replaceChildren();
  if (!executions || executions.length === 0) {
    const empty = document.createElement("p");
    empty.className = "hint";
    empty.textContent = "No execution attempts yet.";
    host.appendChild(empty);
    return;
  }
  for (const execution of executions) {
    const item = document.createElement("div");
    item.className = "run-item";
    const head = document.createElement("div");
    head.className = "run-item-head";
    const kind = document.createElement("strong");
    kind.textContent = `#${execution.id} ${execution.status}`;
    const meta = document.createElement("span");
    meta.textContent = `${execution.executor_name || "-"} · exit ${execution.exit_code ?? "-"}`;
    const time = document.createElement("span");
    time.textContent = fmtTime(execution.started_at);
    head.append(kind, meta, time);
    item.appendChild(head);
    if (execution.session_id) {
      const session = document.createElement("p");
      session.className = "hint";
      session.textContent = `session: ${execution.session_id}`;
      item.appendChild(session);
    }
    if (execution.error) {
      const error = document.createElement("p");
      error.className = "run-comment";
      error.textContent = `error: ${execution.error}`;
      item.appendChild(error);
    }
    if (execution.output_tail) {
      const label = document.createElement("p");
      label.className = "hint";
      label.textContent = "raw output (tail):";
      item.appendChild(label);
      const pre = document.createElement("pre");
      pre.className = "code-block";
      pre.textContent = execution.output_tail;
      item.appendChild(pre);
    }
    host.appendChild(item);
  }
}

function renderRuns(runs) {
  const host = el("aiTaskRuns");
  host.replaceChildren();
  if (runs.length === 0) {
    const empty = document.createElement("p");
    empty.className = "hint";
    empty.textContent = "No records yet.";
    host.appendChild(empty);
    return;
  }
  for (const run of runs) {
    const item = document.createElement("div");
    item.className = "run-item";

    const head = document.createElement("div");
    head.className = "run-item-head";
    const kind = document.createElement("strong");
    kind.textContent = `#${run.id} ${run.kind}`;
    const transition = document.createElement("span");
    transition.textContent = `${run.status_before} -> ${run.status_after} · ${run.source}`;
    const time = document.createElement("span");
    time.textContent = fmtTime(run.created_at);
    head.append(kind, transition, time);
    item.appendChild(head);

    if (run.result) {
      const pre = document.createElement("pre");
      pre.className = "code-block";
      pre.textContent = run.result;
      item.appendChild(pre);
    }
    if (run.comment) {
      const comment = document.createElement("p");
      comment.className = "run-comment";
      comment.textContent = run.comment;
      item.appendChild(comment);
    }
    if (run.score !== null) {
      const score = document.createElement("span");
      score.className = "hint";
      score.textContent = `score: ${run.score}`;
      item.appendChild(score);
    }
    host.appendChild(item);
  }
}

async function copyPrompt(kind) {
  if (!state.detail) return;
  try {
    const data = await api(`/admin/ai-tasks/${state.detail.id}/prompt?kind=${encodeURIComponent(kind)}`);
    el("aiTaskPromptPreview").value = data.prompt;
    copyValue(data.prompt, () => notifyInfo(`${kind} prompt copied`));
  } catch (e) {
    notifyError(e.message);
  }
}

async function copyCommentWithPrefix() {
  if (!state.detail) return;
  const form = el("aiTaskCommentForm");
  const comment = (form.elements.comment.value || state.detail.last_comment || "").trim();
  if (!comment) {
    notifyError("Enter a comment first.");
    return;
  }
  copyValue(`${state.detail.prefix} ${comment}`, () => notifyInfo("Comment copied with task prefix"));
}

async function submitComment(event) {
  event.preventDefault();
  if (!state.detail) return;
  const form = event.target;
  clearNotice(form);
  const comment = form.elements.comment.value.trim();
  const scoreRaw = form.elements.score.value.trim();
  const statusRaw = form.elements.status.value;
  if (!comment && scoreRaw === "" && statusRaw === "") {
    notifyError("Enter a comment, score or status change.", { form });
    return;
  }
  const body = {};
  if (comment) body.comment = comment;
  if (scoreRaw !== "") body.score = Number(scoreRaw);
  if (statusRaw !== "") body.status = Number(statusRaw);
  try {
    const data = await api(`/admin/ai-tasks/${state.detail.id}/comments`, {
      method: "POST",
      body: JSON.stringify(body),
    });
    state.detail = data.task;
    const [runs, executions] = await Promise.all([
      api(`/admin/ai-tasks/${state.detail.id}/runs?limit=100`),
      api(`/admin/ai-tasks/${state.detail.id}/executions?limit=50`),
    ]);
    renderTaskDetail(state.detail, runs.data, executions.data);
    form.reset();
    await loadProjectTasks();
    await loadTasks();
    notifyInfo("Record added");
  } catch (e) {
    notifyError(e.message, { form });
  }
}

async function queueTask(task) {
  // Only an open detail view has an editable prompt. Queue actions from the
  // task-list row omit it so the server renders the normal generated prompt.
  const prompt = state.detail?.id === task.id ? el("aiTaskPromptPreview").value.trim() : null;
  try {
    const data = await api(`/admin/ai-tasks/${task.id}/queue`, {
      method: "POST",
      ...(prompt !== null ? { body: JSON.stringify({ prompt }) } : {}),
    });
    if (state.detail?.id === data.id) {
      state.detail = data;
      el("aiTaskDetailStatus").replaceChildren(statusBadge(data.status, data.queued));
      el("aiTaskDetailQueued").textContent = data.queued ? "yes" : "no";
      el("aiTaskQueue").disabled = true;
    }
    await loadProjectTasks();
    await loadTasks();
    notifyInfo(prompt ? "Task queued with the edited prompt" : "Task queued for an executor");
  } catch (e) {
    notifyError(e.message);
  }
}

async function requeueTask() {
  if (!state.detail) return;
  // Requeue is another dispatch: if the admin edited the prompt, send that
  // text instead of letting the server regenerate it.
  const prompt = el("aiTaskPromptPreview").value.trim();
  try {
    const data = await api(`/admin/ai-tasks/${state.detail.id}/requeue`, {
      method: "POST",
      body: JSON.stringify({ prompt }),
    });
    state.detail = data;
    const [runs, executions] = await Promise.all([
      api(`/admin/ai-tasks/${data.id}/runs?limit=100`),
      api(`/admin/ai-tasks/${data.id}/executions?limit=50`),
    ]);
    renderTaskDetail(data, runs.data, executions.data);
    await loadProjectTasks();
    await loadTasks();
    notifyInfo(prompt ? "Task requeued with the edited prompt" : "Task requeued");
  } catch (e) {
    notifyError(e.message);
  }
}

async function cancelExecution() {
  if (!state.detail) return;
  await askConfirm({
    title: `Cancel execution for ${state.detail.prefix}?`,
    message: "The running execution is marked cancelled and the task enters failed. Requeue it to run again.",
    confirmLabel: "Cancel execution",
    action: async () => {
      const data = await api(`/admin/ai-tasks/${state.detail.id}/cancel-execution`, { method: "POST" });
      state.detail = data;
      const [runs, executions] = await Promise.all([
        api(`/admin/ai-tasks/${data.id}/runs?limit=100`),
        api(`/admin/ai-tasks/${data.id}/executions?limit=50`),
      ]);
      renderTaskDetail(data, runs.data, executions.data);
      await loadProjectTasks();
      await loadTasks();
      notifyInfo("Execution cancelled");
    },
  });
}

async function resetTaskToken() {
  if (!state.detail) return;
  const taskId = state.detail.id;
  await askConfirm({
    title: `Reset token for ${state.detail.prefix}?`,
    message: "The old token stops working immediately. The new execution prompt is generated for you.",
    confirmLabel: "Reset token",
    action: async () => {
      const data = await api(`/admin/ai-tasks/${taskId}/token/reset`, { method: "POST" });
      state.detail = data.task;
      const [runs, executions] = await Promise.all([
        api(`/admin/ai-tasks/${taskId}/runs?limit=100`),
        api(`/admin/ai-tasks/${taskId}/executions?limit=50`),
      ]);
      renderTaskDetail(state.detail, runs.data, executions.data);
      if (data.prompt) el("aiTaskPromptPreview").value = data.prompt;
      await loadProjectTasks();
      await loadTasks();
      notifyInfo("Token reset; the new execution prompt is ready to copy");
    },
  });
}

export function initTasks() {
  el("aiProjectCreateBtn").onclick = () => openProjectDialog("create", null);
  el("aiProjectCancel").onclick = () => closeDialog("aiProjectDialog");
  el("aiProjectForm").onsubmit = submitProject;

  el("aiTaskDrawerClose").onclick = () => {
    closeDialog("aiTaskDrawer");
    state.currentProject = null;
  };
  el("aiTaskDrawer").addEventListener("close", () => {
    state.currentProject = null;
    setDrawerFullscreen(false);
  });
  el("aiTaskDrawerFullscreen").onclick = toggleDrawerFullscreen;
  el("aiTaskDrawerCreate").onclick = () => {
    if (state.currentProject) openTaskDialog("create", null);
  };
  el("aiTaskFilters").onsubmit = (event) => {
    event.preventDefault();
    loadProjectTasks();
  };
  el("aiTaskFilterReset").onclick = () => {
    el("aiTaskStatusFilter").value = "";
    el("aiTaskSearch").value = "";
    loadProjectTasks();
  };

  el("aiTaskDialogCancel").onclick = () => closeDialog("aiTaskDialog");
  el("aiTaskForm").onsubmit = submitTask;
  el("aiTaskProjectSelect").onchange = syncTaskGroupFromProject;

  el("aiTaskDetailClose").onclick = () => {
    closeDialog("aiTaskDetailDialog");
    state.detail = null;
  };
  el("aiTaskDetailDialog").addEventListener("close", () => {
    state.detail = null;
    setTaskDetailFullscreen(false);
  });
  el("aiTaskDetailFullscreen").onclick = toggleTaskDetailFullscreen;
  el("aiTaskDetailRefresh").onclick = () => refreshTaskDetail();
  el("aiTaskCopyResult").onclick = () => {
    const result = el("aiTaskDetailResult").value;
    copyValue(result, () => notifyInfo("Last result copied"));
  };
  el("aiTaskPromptExecute").onclick = () => copyPrompt("execute");
  el("aiTaskPromptContinue").onclick = () => copyPrompt("continue");
  el("aiTaskPromptVerify").onclick = () => copyPrompt("verify");
  el("aiTaskCopyComment").onclick = copyCommentWithPrefix;
  el("aiTaskResetToken").onclick = () => {
    resetTaskToken().catch((e) => notifyError(e.message));
  };
  el("aiTaskRequeue").onclick = () => requeueTask();
  el("aiTaskQueue").onclick = () => {
    if (state.detail) queueTask(state.detail);
  };
  el("aiTaskCancelExecution").onclick = () => cancelExecution();
  el("aiTaskExecutorSelect").onchange = syncExecutorGroupFromSelect;
  el("aiTaskCommentForm").onsubmit = submitComment;
}
