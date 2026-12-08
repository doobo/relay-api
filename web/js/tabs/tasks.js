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
  smallButton,
  wrapButtons,
} from "../core/dom.js";
import { fmtTime } from "../core/format.js";
import { clearNotice, notifyError, notifyInfo } from "../core/notice.js";

const STATUS = {
  0: { label: "init", className: "status-0" },
  1: { label: "running", className: "status-1" },
  2: { label: "finished", className: "status-2" },
  3: { label: "discarded", className: "status-3" },
};

const state = {
  projects: [],
  tasks: [],
  currentProject: null,
  detail: null,
};

function statusBadge(status) {
  const meta = STATUS[status] ?? { label: "unknown", className: "status-3" };
  return badge(`${status} - ${meta.label}`, meta.className);
}

function plainButton(text, onClick, className = "small") {
  const button = document.createElement("button");
  button.type = "button";
  button.textContent = text;
  button.className = className;
  button.onclick = onClick;
  return button;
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

function projectPayload(form) {
  return {
    code: form.elements.code.value.trim(),
    name: form.elements.name.value.trim(),
    workdir: form.elements.workdir.value.trim(),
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
    fillTable(
      "aiProjectsTable",
      state.projects.map((project) => [
        project.id,
        project.code,
        project.name,
        project.workdir,
        badge(project.enabled ? "ON" : "OFF", project.enabled ? "on" : "off"),
        String(project.task_count),
        fmtTime(project.updated_at),
        wrapButtons(
          plainButton("Details", () => openTaskDrawer(project)),
          smallButton("Edit", () => openProjectDialog("edit", project)),
          smallButton("Delete", () =>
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
  el("aiProjectDialogTitle").textContent = mode === "edit" && project ? `Edit project ${project.code}` : "New AI project";
  el("aiProjectSubmit").textContent = mode === "edit" ? "Save" : "Create";
  if (mode === "edit" && project) {
    form.elements.code.value = project.code;
    form.elements.name.value = project.name;
    form.elements.workdir.value = project.workdir;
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
    ? `${project.workdir} · ${project.task_count} tasks · ${project.enabled ? "enabled" : "disabled"}`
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
    el("aiTaskDrawerCount").textContent = `${data.total} task${data.total === 1 ? "" : "s"}`;
    fillTable(
      "aiTasksTable",
      state.tasks.map((task) => [
        task.prefix,
        task.title,
        statusBadge(task.status),
        task.score === null ? "-" : String(task.score),
        String(task.run_count),
        fmtTime(task.updated_at),
        wrapButtons(
          plainButton("View", () => openTaskDetail(task.id)),
          smallButton("Edit", () => openTaskDialog("edit", task)),
          smallButton("Discard", () =>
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
          ),
        ),
      ]),
    );
  } catch (e) {
    fillTableMessage("aiTasksTable", `Failed to load: ${e.message}`, { error: true });
    el("aiTaskDrawerCount").textContent = "";
  }
}

function openTaskDialog(mode, task) {
  const form = el("aiTaskForm");
  form.reset();
  form.dataset.id = task ? String(task.id) : "";
  form.dataset.mode = mode;
  form.elements.priority.value = "100";
  el("aiTaskDialogTitle").textContent = mode === "edit" && task ? `Edit ${task.prefix}` : "New AI task";
  el("aiTaskDialogSubmit").textContent = mode === "edit" ? "Save" : "Create";

  const preferred = task?.project_id ?? state.currentProject?.id ?? state.projects.find((project) => project.enabled)?.id ?? "";
  fillTaskProjectSelect(preferred, mode === "edit");
  form.elements.projectId.disabled = mode === "edit";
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
    const [task, runs] = await Promise.all([
      api(`/admin/ai-tasks/${id}`),
      api(`/admin/ai-tasks/${id}/runs?limit=100`),
    ]);
    state.detail = task;
    renderTaskDetail(task, runs.data);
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

function renderTaskDetail(task, runs) {
  el("aiTaskDetailTitle").textContent = `${task.prefix} ${task.title}`;
  el("aiTaskDetailPrefix").textContent = task.prefix;
  el("aiTaskDetailProject").textContent = task.project_code;
  el("aiTaskDetailStatus").replaceChildren(statusBadge(task.status));
  el("aiTaskDetailScore").textContent = task.score === null ? "-" : String(task.score);
  el("aiTaskDetailToken").textContent = `${task.token_prefix}...`;
  el("aiTaskDetailUpdated").textContent = fmtTime(task.updated_at);
  el("aiTaskDetailContent").textContent = task.content;
  el("aiTaskDetailResult").textContent = task.last_result || "(no result yet)";
  renderRuns(runs);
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
    const runs = await api(`/admin/ai-tasks/${state.detail.id}/runs?limit=100`);
    renderTaskDetail(state.detail, runs.data);
    form.reset();
    await loadProjectTasks();
    await loadTasks();
    notifyInfo("Record added");
  } catch (e) {
    notifyError(e.message, { form });
  }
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
      const runs = await api(`/admin/ai-tasks/${taskId}/runs?limit=100`);
      renderTaskDetail(state.detail, runs.data);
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

  el("aiTaskDetailClose").onclick = () => {
    closeDialog("aiTaskDetailDialog");
    state.detail = null;
  };
  el("aiTaskDetailDialog").addEventListener("close", () => {
    state.detail = null;
    setTaskDetailFullscreen(false);
  });
  el("aiTaskDetailFullscreen").onclick = toggleTaskDetailFullscreen;
  el("aiTaskPromptExecute").onclick = () => copyPrompt("execute");
  el("aiTaskPromptContinue").onclick = () => copyPrompt("continue");
  el("aiTaskPromptVerify").onclick = () => copyPrompt("verify");
  el("aiTaskCopyComment").onclick = copyCommentWithPrefix;
  el("aiTaskResetToken").onclick = () => {
    resetTaskToken().catch((e) => notifyError(e.message));
  };
  el("aiTaskCommentForm").onsubmit = submitComment;
}
