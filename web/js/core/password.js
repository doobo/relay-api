/**
 * Password helpers shared by the login page and the password dialogs:
 * show/hide toggles, random password generation and validation.
 */

export const MIN_PASSWORD_LENGTH = 8;

/**
 * Characters for a generated password. Ambiguity-prone glyphs (0/O, 1/l/I) are
 * left out so the value survives being read out loud or copied by hand.
 */
const PASSWORD_ALPHABET = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789!@#$%^&*-_=+";

/** Random password for a reset that was submitted blank. */
export function generatePassword(length = 16) {
  const bytes = crypto.getRandomValues(new Uint8Array(length));
  return Array.from(bytes, (b) => PASSWORD_ALPHABET[b % PASSWORD_ALPHABET.length]).join("");
}

/** Apply the visible/hidden state to one toggle button and its input. */
function setToggleState(button, input, visible) {
  input.type = visible ? "text" : "password";
  button.setAttribute("aria-pressed", String(visible));
  const label = visible ? "Hide password" : "Show password";
  button.setAttribute("aria-label", label);
  button.title = label;
}

/** Wire every `[data-password-toggle]` button under root (idempotent). */
export function initPasswordToggles(root = document) {
  for (const button of root.querySelectorAll("[data-password-toggle]")) {
    if (button.dataset.passwordBound) continue;
    const input = document.getElementById(button.dataset.passwordToggle);
    if (!input) continue;
    button.dataset.passwordBound = "1";
    button.addEventListener("click", () => {
      const visible = input.type === "password";
      setToggleState(button, input, visible);
      const end = input.value.length;
      input.focus({ preventScroll: true });
      try {
        input.setSelectionRange(end, end);
      } catch {
        // Some input states do not support selection ranges; focus is enough.
      }
    });
  }
}

/** Return toggles in root to the masked default (after a form reset/close). */
export function resetPasswordToggles(root = document) {
  for (const button of root.querySelectorAll("[data-password-toggle]")) {
    const input = document.getElementById(button.dataset.passwordToggle);
    if (input) setToggleState(button, input, false);
  }
}

/** Inline validation for the self-service password change dialog. */
export function validatePasswordChange(current, next, confirm) {
  if (!current) return "Enter your current password.";
  if (next.length < MIN_PASSWORD_LENGTH) {
    return `New password must be at least ${MIN_PASSWORD_LENGTH} characters.`;
  }
  if (next === current) return "New password must differ from the current password.";
  if (next !== confirm) return "The new passwords do not match.";
  return "";
}
