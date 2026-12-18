/**
 * Unit tests for password helpers (no DOM). The toggle wiring is exercised in
 * the browser; validation and generation are pure and covered here.
 */

import { expect, test } from "bun:test";
import { MIN_PASSWORD_LENGTH, generatePassword, validatePasswordChange } from "./password.js";

test("validatePasswordChange requires the current password", () => {
  expect(validatePasswordChange("", "newpass1", "newpass1")).toBe("Enter your current password.");
});

test("validatePasswordChange enforces the minimum length", () => {
  const short = "a".repeat(MIN_PASSWORD_LENGTH - 1);
  expect(validatePasswordChange("oldpass1", short, short)).toBe(
    `New password must be at least ${MIN_PASSWORD_LENGTH} characters.`,
  );
});

test("validatePasswordChange rejects reusing the current password", () => {
  expect(validatePasswordChange("oldpass1", "oldpass1", "oldpass1")).toBe(
    "New password must differ from the current password.",
  );
});

test("validatePasswordChange requires the confirmation to match", () => {
  expect(validatePasswordChange("oldpass1", "newpass1", "newpass2")).toBe(
    "The new passwords do not match.",
  );
});

test("validatePasswordChange accepts a valid matching change", () => {
  expect(validatePasswordChange("oldpass1", "newpass1", "newpass1")).toBe("");
});

test("generatePassword uses the requested length and unambiguous glyphs", () => {
  const generated = generatePassword(20);
  expect(generated).toHaveLength(20);
  expect(generated).not.toMatch(/[0O1lI]/);
});
