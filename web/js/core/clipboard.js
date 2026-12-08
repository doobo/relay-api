/**
 * Clipboard helpers with a legacy fallback.
 *
 * Modern browsers expose navigator.clipboard.writeText; older/insecure
 * contexts do not. The fallback uses a temporary textarea + execCommand.
 * `copyValue` only invokes the callback when a copy method reports success.
 */

export function copyValue(value, fnc) {
  if (!value) return;

  const done = () => {
    if (typeof fnc === "function") fnc(value);
  };

  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    try {
      navigator.clipboard.writeText(value).then(done).catch((err) => {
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
  const textarea = document.createElement("textarea");
  textarea.value = value;
  textarea.setAttribute("readonly", "");
  textarea.style.position = "absolute";
  textarea.style.left = "-9999px";
  document.body.appendChild(textarea);
  textarea.select();
  textarea.setSelectionRange(0, textarea.value.length);
  try {
    const ok = document.execCommand("copy");
    if (ok && typeof fnc === "function") fnc(value);
  } catch (err) {
    console.error("Fallback copy failed:", err);
  } finally {
    document.body.removeChild(textarea);
  }
}
