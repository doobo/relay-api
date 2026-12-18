/** Session lifecycle: the login page, logout, and the header account menu. */

import { api, getToken, onTokenChange, setToken } from "./api.js";
import { closeDialog, el, openDialog } from "./dom.js";
import { clearNotice, notifyError } from "./notice.js";
import { MIN_PASSWORD_LENGTH, resetPasswordToggles, validatePasswordChange } from "./password.js";
import { loadRole } from "./perms.js";
import { selectTab } from "./tabs.js";

let wasLoggedIn = false;
let pendingSignOutStatus = null;
let loginPending = false;
let passwordPending = false;

/**
 * Message the login page shows after a sign-out the user triggered (a password
 * change, where the server invalidated every session). Rendered - and cleared -
 * the next time the login view appears, so it is never shown twice.
 */
export function setSignOutStatus(message) {
  pendingSignOutStatus = message;
}

/**
 * Switch between the dedicated login page and the app view. The header, tab
 * bar and main content are all tagged .app-view.
 */
function renderAuthUi(loggedIn) {
  el("loginView").classList.toggle("hidden", loggedIn);
  for (const node of document.querySelectorAll(".app-view")) {
    node.classList.toggle("hidden", !loggedIn);
  }

  // Only report a sign-out (logout / expired session), never the first load.
  // The line is the same element core/notice.js renders login failures into,
  // so drop the failure colour before writing a status message.
  const notice = el("loginNotice");
  notice.classList.toggle("hidden", loggedIn || !wasLoggedIn);
  if (!loggedIn && wasLoggedIn) {
    notice.classList.remove("error");
    notice.textContent = pendingSignOutStatus || "Session ended. Sign in to continue.";
    pendingSignOutStatus = null;
  }
  wasLoggedIn = loggedIn;

  if (!loggedIn) {
    closeUserMenu();
    // A session can expire while a dialog is open; modal dialogs live above
    // the login view, so close them rather than leave them covering it.
    for (const dialog of document.querySelectorAll("dialog[open]")) dialog.close();
    el("changePasswordBtn").classList.add("hidden");
  }
  if (loggedIn) {
    // loadRole() also records the role for core/perms.js, so the header name
    // and the read-only decision come from the same /me call.
    loadRole()
      .then((me) => {
        el("authUser").textContent = me.user ? me.user.username : "admin token";
        // Only login sessions can change their password; the static
        // ADMIN_TOKEN has no account row.
        el("changePasswordBtn").classList.toggle("hidden", !(me.via === "session" && me.user));
      })
      .catch(() => {});
  }
}

/** Username dropdown holding the account actions. */
function openUserMenu(open) {
  el("userMenuPanel").classList.toggle("hidden", !open);
  el("userMenuToggle").setAttribute("aria-expanded", String(open));
}

function closeUserMenu() {
  openUserMenu(false);
}

function initUserMenu() {
  const menu = el("userMenu");
  const panel = el("userMenuPanel");

  el("userMenuToggle").onclick = () => openUserMenu(panel.classList.contains("hidden"));
  // Every entry leaves the menu, so close it before the action runs.
  el("accountMenuBtn").addEventListener("click", () => {
    closeUserMenu();
    selectTab("settings");
  });
  el("changePasswordBtn").addEventListener("click", () => {
    closeUserMenu();
    openChangePasswordDialog();
  });
  el("logoutBtn").addEventListener("click", closeUserMenu);

  document.addEventListener("click", (e) => {
    if (!menu.contains(e.target)) closeUserMenu();
  });
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") closeUserMenu();
  });
}

/** Base64-encode bytes (btoa only takes a binary string). */
function toBase64(buffer) {
  const bytes = new Uint8Array(buffer);
  let binary = "";
  for (const byte of bytes) binary += String.fromCharCode(byte);
  return btoa(binary);
}

/** Base64-decode a binary string into bytes. */
function fromBase64(value) {
  const binary = atob(value);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i);
  return bytes;
}

/**
 * Preferred scheme: fresh AES-GCM key encrypts {username, password, nonce},
 * wrapped with the server's RSA-OAEP public key. Needs crypto.subtle, which
 * browsers only expose in a secure context (https:// or http://localhost).
 */
async function encryptWithWebCrypto(challenge, username, password) {
  const publicKey = await crypto.subtle.importKey(
    "jwk",
    challenge.publicKey,
    { name: "RSA-OAEP", hash: "SHA-256" },
    false,
    ["encrypt"],
  );

  const aesKey = await crypto.subtle.generateKey({ name: "AES-GCM", length: 256 }, true, [
    "encrypt",
  ]);
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const payload = new TextEncoder().encode(
    JSON.stringify({ username, password, nonce: challenge.nonce }),
  );
  const data = await crypto.subtle.encrypt({ name: "AES-GCM", iv }, aesKey, payload);
  const rawKey = await crypto.subtle.exportKey("raw", aesKey);
  const key = await crypto.subtle.encrypt({ name: "RSA-OAEP" }, publicKey, rawKey);

  return { key: toBase64(key), iv: toBase64(iv), data: toBase64(data) };
}

/**
 * Fallback for insecure contexts (plain HTTP on a LAN address), where
 * crypto.subtle is unavailable: TweetNaCl's anonymous box (X25519 +
 * XSalsa20-Poly1305), loaded on demand. Only crypto.getRandomValues is needed,
 * which browsers expose even without a secure context.
 */
async function encryptWithTweetNacl(challenge, username, password) {
  if (!globalThis.crypto?.getRandomValues || !challenge.box?.publicKey) {
    throw new Error(
      "This browser cannot encrypt the login; open the admin UI in an up-to-date browser.",
    );
  }
  const { nacl } = await import("./nacl.js");

  const keyPair = nacl.box.keyPair();
  const nonce = nacl.randomBytes(nacl.box.nonceLength);
  const payload = new TextEncoder().encode(
    JSON.stringify({ username, password, nonce: challenge.nonce }),
  );
  const data = nacl.box(payload, nonce, fromBase64(challenge.box.publicKey), keyPair.secretKey);

  return {
    publicKey: toBase64(keyPair.publicKey),
    nonce: toBase64(nonce),
    data: toBase64(data),
  };
}

/**
 * Fetches a one-time challenge and encrypts the credentials with whichever
 * scheme this browser supports. The password is never sent in the clear.
 *
 * cache: "no-store" keeps browsers (and any proxy that honours it) from
 * serving a cached challenge: the nonce inside is single-use, so a replayed
 * challenge always fails the login with "invalid or expired". The request is
 * a POST for the same reason: responses to POST are never cached by default,
 * so a CDN in front of the origin cannot serve a stale challenge.
 */
async function buildLoginBody(username, password) {
  const challenge = await api("/admin/auth/challenge", { method: "POST", cache: "no-store" });
  if (globalThis.crypto?.subtle && challenge.publicKey) {
    return { encrypted: await encryptWithWebCrypto(challenge, username, password) };
  }
  return { box: await encryptWithTweetNacl(challenge, username, password) };
}

/** A stale challenge (cached page, restarted server, failover) fails the
 * login with this 400; rebuilding the body fetches a fresh challenge. */
function isStaleChallengeError(e) {
  return e?.message?.startsWith("400:") && e.message.includes("invalid or expired");
}

async function postLogin(body) {
  return api("/admin/auth/login", {
    method: "POST",
    body: JSON.stringify(body),
  });
}

export function initAuth() {
  const loginForm = el("loginForm");
  const changeForm = el("changePasswordForm");

  // A real form, so Enter submits it natively on every platform.
  loginForm.onsubmit = async (event) => {
    event.preventDefault();
    if (loginPending) return;
    clearNotice(loginForm);
    const username = el("loginUsername").value.trim();
    const password = el("loginPassword").value;
    if (!username || !password) return notifyError("Enter username and password.", { form: loginForm });

    loginPending = true;
    setLoginBusy(true);
    try {
      // The password never leaves the browser in the clear.
      try {
        const res = await postLogin(await buildLoginBody(username, password));
        loginForm.reset();
        resetPasswordToggles(loginForm);
        setToken(res.token);
      } catch (e) {
        // One transparent retry with a fresh challenge: the first attempt may
        // have used a stale challenge (cached response, server restart or a
        // failover to another instance), and its nonce is already spent.
        if (!isStaleChallengeError(e)) throw e;
        const res = await postLogin(await buildLoginBody(username, password));
        loginForm.reset();
        resetPasswordToggles(loginForm);
        setToken(res.token);
      }
    } catch (e) {
      notifyError(`Login failed: ${e.message}`, { form: loginForm });
      el("loginPassword").focus();
    } finally {
      loginPending = false;
      setLoginBusy(false);
    }
  };

  // Typing again clears the previous failure.
  for (const id of ["loginUsername", "loginPassword"]) {
    el(id).addEventListener("input", () => clearNotice(loginForm));
  }

  // Self-service password change, opened from the account menu or Settings.
  el("changePasswordCancel").onclick = () => closeDialog("changePasswordDialog");
  el("changePasswordDialog").addEventListener("close", () => resetChangePasswordForm());
  changeForm.onsubmit = async (event) => {
    event.preventDefault();
    if (passwordPending) return;
    clearNotice(changeForm);
    const current = changeForm.elements.currentPassword.value;
    const next = changeForm.elements.newPassword.value;
    const confirm = changeForm.elements.confirmPassword.value;
    const problem = validatePasswordChange(current, next, confirm);
    if (problem) {
      notifyError(problem, { form: changeForm });
      const focusId = !current
        ? "changePwCurrent"
        : next.length < MIN_PASSWORD_LENGTH || next === current
          ? "changePwNew"
          : "changePwConfirm";
      el(focusId).focus();
      return;
    }

    const submit = el("changePasswordSubmit");
    passwordPending = true;
    submit.disabled = true;
    try {
      await api("/admin/auth/password", {
        method: "PUT",
        body: JSON.stringify({ currentPassword: current, newPassword: next }),
      });
      changeForm.reset();
      resetPasswordToggles(changeForm);
      closeDialog("changePasswordDialog");
      // The server invalidated every session, so this one ends too. The
      // message rides along to the login page's own notice line.
      setSignOutStatus("Password changed - sign in again with the new password.");
      setToken("");
    } catch (e) {
      // A rejected session has already cleared the token and closed the
      // dialog; only account-level failures (wrong current password, ...)
      // belong inline in the still-open form.
      if (getToken()) notifyError(e.message, { form: changeForm });
    } finally {
      passwordPending = false;
      submit.disabled = false;
    }
  };

  el("logoutBtn").onclick = async () => {
    try {
      await api("/admin/auth/logout", { method: "POST" });
    } catch {}
    setToken("");
  };

  initUserMenu();

  onTokenChange(renderAuthUi);
  renderAuthUi(Boolean(getToken()));
}

/** Switch the login button into its pending state while credentials verify. */
function setLoginBusy(busy) {
  const button = el("loginBtn");
  const icon = button.querySelector(".login-submit-icon");
  const use = icon?.querySelector("use");
  const label = button.querySelector(".btn-label");
  button.disabled = busy;
  button.classList.toggle("is-busy", busy);
  if (busy) button.setAttribute("aria-busy", "true");
  else button.removeAttribute("aria-busy");
  if (use) use.setAttribute("href", busy ? "#feather-refresh-cw" : "#feather-log-in");
  if (icon) icon.classList.toggle("spin", busy);
  if (label) label.textContent = busy ? "Signing in…" : "Log in";
}

/** Clear a password dialog back to a fresh, masked form. */
function resetChangePasswordForm() {
  const form = el("changePasswordForm");
  form.reset();
  resetPasswordToggles(form);
  clearNotice(form);
  el("changePasswordSubmit").disabled = false;
}

/** Open the self-service password change dialog. */
export function openChangePasswordDialog() {
  resetChangePasswordForm();
  openDialog("changePasswordDialog");
  setTimeout(() => el("changePwCurrent").focus(), 0);
}
