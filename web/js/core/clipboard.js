/**
 * Clipboard helpers with a legacy fallback.
 *
 * Modern browsers expose navigator.clipboard.writeText, but only in secure
 * contexts (HTTPS or localhost); the admin UI is often served over plain HTTP,
 * where it is absent. The fallback uses a temporary textarea + execCommand.
 *
 * The textarea must live inside the topmost open <dialog>: showModal() marks
 * everything outside that dialog as inert, and an inert textarea cannot be
 * focused or selected, so execCommand("copy") silently fails. That is why
 * copying used to work over HTTPS (Clipboard API) but not over HTTP, where the
 * fallback runs and the copy buttons sit inside dialogs.
 *
 * `copyValue` only invokes the callback when a copy method reports success. If
 * every method is blocked, it opens a small dialog with the text selected so
 * the user can still copy it with Ctrl+C / Cmd+C.
 */

function copyHost() {
  const dialogs = document.querySelectorAll("dialog[open]");
  return dialogs.length ? dialogs[dialogs.length - 1] : document.body;
}

export function copyValue(value, fnc) {
  if (!value) return;

  const done = () => {
    if (typeof fnc === "function") fnc(value);
  };

  let clipboard = null;
  try {
    clipboard = navigator.clipboard;
  } catch (err) {
    console.warn("Clipboard API unavailable, trying fallback:", err);
  }

  if (clipboard && typeof clipboard.writeText === "function") {
    try {
      clipboard.writeText(value).then(done).catch((err) => {
        console.warn("Clipboard API copy failed, trying fallback:", err);
        fallbackCopy(value, fnc);
      });
      return;
    } catch (err) {
      console.warn("Clipboard API copy failed, trying fallback:", err);
    }
  }

  fallbackCopy(value, fnc);
}

export function fallbackCopy(value, fnc) {
  if (!value) return;

  const host = copyHost();
  const active = document.activeElement;
  const textarea = document.createElement("textarea");
  textarea.value = value;
  textarea.setAttribute("readonly", "");
  textarea.setAttribute("aria-hidden", "true");
  // Keep it rendered (display:none cannot be selected) but invisible. Because
  // it is inside the dialog, it is not inert and can take focus/selection.
  textarea.style.position = "fixed";
  textarea.style.top = "0";
  textarea.style.left = "0";
  textarea.style.width = "1px";
  textarea.style.height = "1px";
  textarea.style.padding = "0";
  textarea.style.border = "0";
  textarea.style.opacity = "0";
  textarea.style.pointerEvents = "none";
  host.appendChild(textarea);

  let copied = false;
  try {
    textarea.focus({ preventScroll: true });
    textarea.select();
    textarea.setSelectionRange(0, textarea.value.length);
    copied = document.execCommand("copy");
  } catch (err) {
    console.error("Fallback copy failed:", err);
  } finally {
    textarea.remove();
    if (active && active !== textarea && typeof active.focus === "function") {
      try {
        active.focus({ preventScroll: true });
      } catch {
        active.focus();
      }
    }
  }

  if (copied) {
    if (typeof fnc === "function") fnc(value);
    return;
  }

  showManualCopy(value, fnc);
}

/** Last resort for browsers that block every programmatic copy. */
function showManualCopy(value, fnc) {
  const dialog = document.createElement("dialog");
  dialog.className = "dialog";

  const head = document.createElement("div");
  head.className = "dialog-head";
  const title = document.createElement("h3");
  title.textContent = "Copy manually";
  head.appendChild(title);

  const body = document.createElement("div");
  body.className = "dialog-body";
  const hint = document.createElement("p");
  hint.className = "hint";
  hint.textContent =
    "This browser blocked automatic copying. The text below is selected: press Ctrl+C (Cmd+C on macOS) to copy it.";
  const textarea = document.createElement("textarea");
  textarea.className = "prompt-preview";
  textarea.rows = 8;
  textarea.readOnly = true;
  textarea.value = value;
  body.append(hint, textarea);

  const actions = document.createElement("div");
  actions.className = "dialog-actions";
  const copy = document.createElement("button");
  copy.type = "button";
  copy.className = "small";
  copy.textContent = "Copy";
  const close = document.createElement("button");
  close.type = "button";
  close.className = "secondary";
  close.textContent = "Close";
  actions.append(copy, close);

  dialog.append(head, body, actions);
  document.body.appendChild(dialog);
  dialog.addEventListener("close", () => dialog.remove());
  close.onclick = () => dialog.close();
  copy.onclick = () => {
    textarea.focus({ preventScroll: true });
    textarea.select();
    textarea.setSelectionRange(0, textarea.value.length);
    let ok = false;
    try {
      ok = document.execCommand("copy");
    } catch (err) {
      console.error("Manual copy failed:", err);
    }
    if (ok) {
      dialog.close();
      if (typeof fnc === "function") fnc(value);
    } else {
      hint.textContent = "Press Ctrl+C (Cmd+C on macOS) to copy the selected text.";
      textarea.focus();
      textarea.select();
    }
  };

  dialog.showModal();
  textarea.focus({ preventScroll: true });
  textarea.select();
  textarea.setSelectionRange(0, textarea.value.length);
}
