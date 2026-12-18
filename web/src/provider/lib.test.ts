import { describe, expect, it } from "vitest";
import type { CredentialView, QuotaView } from "@core/api/types";
import { modelUsage, quotaGroups } from "@core/lib/credentials";
import { newEditor, pickableModels, pickerRows } from "@core/lib/editor";
import { apiWalletBalance, apiWalletBlocked, concurrencyForTier, concurrencyLimit, listedFor, planWindows, sessionQuota, summarizeKeys, taskLimitReached, validSessionCookie, windowTokens } from "./lib";
import { plugin } from "./plugin";
import type { AccountUsage, ModelView, UsageWindow } from "./types";

function cred(over: Partial<CredentialView>): CredentialView {
  return {
    auth_index: "a1", id: "f1", name: "opendesign-1.json", label: "", key_masked: "sk-…1", disabled: false, unavailable: false,
    priority: 0, prefix: null, effective_prefix: "opendesign", all_models: true, models: null, registered_models: 0,
    registered_known: true, success: 0, failed: 0, ...over,
  };
}

function model(id: string, keys: string[], chat = true): ModelView {
  return { id, chat, enabled: true, keys };
}

function win(requests: number, input: number, output: number): UsageWindow {
  return { requests, failed: 0, input_tokens: input, cached_tokens: 0, output_tokens: output, reasoning_tokens: 0 };
}

const models = [model("deepseek-v4-pro", ["k1", "k2"]), model("claude-top-5", ["k2"]), model("embed", ["k1"], false)];

describe("per-key model lists", () => {
  it("lists a model for a key only when its plan does", () => {
    expect(listedFor(models[1], { key_id: "k1", listed_models: 1 })).toBe(false);
    expect(listedFor(models[1], { key_id: "k2", listed_models: 2 })).toBe(true);
    // Unknown list: everything counts.
    expect(listedFor(models[1], { key_id: "k1" })).toBe(true);
  });

  it("counts all-model keys only for the chat models of their plan", () => {
    const usage = modelUsage([cred({ auth_index: "a1", key_id: "k1", listed_models: 1 }), cred({ auth_index: "a2", key_id: "k2", listed_models: 2 })], models);
    expect(usage.get("deepseek-v4-pro")?.keys).toBe(2);
    expect(usage.get("claude-top-5")?.keys).toBe(1);
    expect(usage.has("embed")).toBe(false);
  });

  it("scopes the picker to the edited key and keeps selected models outside it", () => {
    const ed = newEditor(1, "edit", cred({ key_id: "k1", listed_models: 1 }), "opendesign");
    expect(ed.scope).toEqual({ key_id: "k1", listed_models: 1 });
    const rows = pickerRows(pickableModels(models, ed), ["claude-top-5"], "");
    expect(rows.map((r) => r.id)).toEqual(["claude-top-5", "deepseek-v4-pro", "embed"]);
    expect(rows[0].missing).toBe(true);
    const adding = newEditor(2, "add", null, "opendesign");
    expect(adding.scope).toBeUndefined();
    expect(pickerRows(pickableModels(models, adding), [], "").length).toBe(3);
    // A key whose list is not loaded yet is not scoped.
    expect(newEditor(3, "edit", cred({ key_id: "k1" }), "opendesign").scope).toBeUndefined();
  });
});

describe("usage", () => {
  it("sums loaded keys per window", () => {
    const usage = (n: number): QuotaView => ({
      five_hours: win(n, 100 * n, 10 * n), day: win(2 * n, 0, 0), week: win(3 * n, 0, 0), month: win(4 * n, 1000, 0), fetched_at: "",
    });
    const creds = [cred({ auth_index: "a1" }), cred({ auth_index: "a2", disabled: true }), cred({ auth_index: "a3" })];
    const sum = summarizeKeys(creds, {
      a1: { state: "ok", data: usage(1) },
      a2: { state: "ok", data: usage(2) },
      a3: { state: "error", error: "log off" },
    });
    expect(sum.total).toBe(3);
    expect(sum.enabled).toBe(2);
    expect(sum.loaded).toBe(2);
    expect(sum.failed).toBe(1);
    expect(sum.windows.five_hours.requests).toBe(3);
    expect(windowTokens(sum.windows.five_hours)).toBe(330);
    expect(windowTokens(sum.windows.month)).toBe(2000);
  });

  it("loads every readable key side by side, or only the missing ones", () => {
    const creds = [cred({ auth_index: "a1" }), cred({ auth_index: "a2", read_error: "bad" }), cred({ auth_index: "a3" })];
    expect(quotaGroups(creds, {}, false)).toEqual([["a1"], ["a3"]]);
    expect(quotaGroups(creds, { a1: { state: "ok" } }, false)).toEqual([["a3"]]);
    expect(quotaGroups(creds, { a1: { state: "ok" } }, true)).toEqual([["a1"], ["a3"]]);
    expect(plugin.quotaRefresh).toBe(true);
  });

  it("lists the account's windows with a limit, shortest first", () => {
    const w = (kind: string, duration_seconds: number, limit: number) => ({ kind, duration_seconds, used: 0, limit, remaining: limit });
    const windows = planWindows({ eligible: true, windows: [w("7d", 604800, 5000), w("0", 60, 0), w("5h", 18000, 1000)] });
    expect(windows.map((x) => x.kind)).toEqual(["5h", "7d"]);
    expect(planWindows(undefined)).toEqual([]);
  });
});

describe("session cookie limits", () => {
  const account = (over: Partial<AccountUsage>): AccountUsage => ({ eligible: true, windows: [], ...over });

  it("marks plan limits read with a browser session cookie as unsafe", () => {
    expect(sessionQuota(cred({ account: { email: "me@example.com", unsafe: true } }), undefined)).toBe(true);
    expect(sessionQuota(cred({ account: { email: "me@example.com" } }), account({}))).toBe(false);
    expect(sessionQuota(cred({}), account({ session: true }))).toBe(true);
    expect(sessionQuota(cred({}), undefined)).toBe(false);
  });

  it("derives the concurrency limit from the live view, else the plan tier", () => {
    expect(concurrencyForTier("go")).toBe(10);
    expect(concurrencyForTier("Go")).toBe(10);
    expect(concurrencyForTier("plus")).toBe(20);
    expect(concurrencyForTier("pro")).toBe(30);
    expect(concurrencyForTier("max")).toBe(50);
    expect(concurrencyForTier("free")).toBe(0);
    expect(concurrencyForTier(undefined)).toBe(0);
    expect(concurrencyLimit(account({ tier: "go", concurrency_limit: 10 }))).toBe(10);
    expect(concurrencyLimit(account({ tier: "pro" }))).toBe(30);
    expect(concurrencyLimit(account({ tier: "pro", concurrency_limit: 12 }))).toBe(12);
    expect(concurrencyLimit(undefined)).toBe(0);
  });

  it("flags a reached task limit and an unavailable API wallet", () => {
    expect(taskLimitReached(account({ task_check: "task_limit" }))).toBe(true);
    expect(taskLimitReached(account({ task_check: "ready" }))).toBe(false);
    expect(taskLimitReached(undefined)).toBe(false);
    expect(apiWalletBalance({ balance_usd: "0.0000" })).toBe(0);
    expect(apiWalletBalance({ status: "available" })).toBeNaN();
    expect(apiWalletBlocked({ status: "available" })).toBe(false);
    expect(apiWalletBlocked({ status: "insufficient", reason: "first_recharge_required" })).toBe(true);
    expect(apiWalletBlocked(undefined)).toBe(false);
  });

  it("accepts one cookie value only, as the plugin does", () => {
    expect(validSessionCookie("__Secure-better-auth.session_token=abc.def")).toBe(true);
    expect(validSessionCookie("abc.def-ghi_jkl012345")).toBe(true);
    expect(validSessionCookie("token with spaces")).toBe(false);
    expect(validSessionCookie("a=b; c=d")).toBe(false);
    expect(validSessionCookie("short")).toBe(false);
    expect(validSessionCookie("")).toBe(false);
  });

  it("keeps a saved cookie when the editor input is empty and removes it only when asked", () => {
    const minted = { ...cred({}), session_cookie_masked: "__Secure-better-auth.session_token=…cdef" };
    const ed = newEditor(1, "edit", minted, "opendesign");
    expect(ed.sessionCookie).toBe("");
    expect(ed.sessionCookieClear).toBe(false);
    expect(ed.sessionCookieSaved).toBe("__Secure-better-auth.session_token=…cdef");
    const body: Record<string, unknown> = {};
    expect(plugin.editor.build!(ed, body as never, false)).toBeUndefined();
    expect("session_cookie" in body).toBe(false);
    expect(plugin.editor.reloadsQuota!(body as never)).toBe(false);

    // A typed cookie is validated and sent.
    const typed = { ...ed, sessionCookie: " __Secure-better-auth.session_token=new-value " };
    expect(plugin.editor.build!(typed, body as never, false)).toBeUndefined();
    expect(body.session_cookie).toBe("__Secure-better-auth.session_token=new-value");
    expect(plugin.editor.reloadsQuota!(body as never)).toBe(true);
    expect(plugin.editor.clearSecrets!(typed)).toEqual({ sessionCookie: "" });

    // The checkbox removes the saved cookie, and wins over a typed one.
    const clearing = { ...ed, sessionCookieClear: true };
    const clearBody: Record<string, unknown> = {};
    expect(plugin.editor.build!(clearing, clearBody as never, false)).toBeUndefined();
    expect(clearBody.session_cookie).toBe("");
    expect(plugin.editor.reloadsQuota!(clearBody as never)).toBe(true);
    const clearingWithText = { ...clearing, sessionCookie: "abc" };
    const bothBody: Record<string, unknown> = {};
    expect(plugin.editor.build!(clearingWithText, bothBody as never, false)).toBeUndefined();
    expect(bothBody.session_cookie).toBe("—".length ? "" : "");
    expect(plugin.editor.clearSecrets!(clearing)).toBeNull();

    // Bad input is refused, on add too.
    expect(plugin.editor.build!({ ...ed, sessionCookie: "has space" }, {} as never, true)).toBe("form.badSessionCookie");
    const added = newEditor(2, "add", null, "opendesign");
    expect(added.sessionCookieSaved).toBe("");
  });
});
