// sessions.js - review and revoke active administrator sessions.

import { button, card, confirmDialog, element, message, pageHeader, toast } from "./components.js";

export function createSessionsPage(ctx) {
  const status = element("div", { "aria-live": "polite" });
  const inventory = element("div");
  const refreshButton = button("Refresh", () => void refresh(), { kind: "secondary", icon: "refresh" });
  const page = element("div", {}, pageHeader("Sessions", "Review active sign-ins and revoke sessions you no longer recognize."),
    element("div", { className: "toolbar" }, refreshButton), status, card("Active sessions", inventory));

  async function refresh() {
    refreshButton.disabled = true;
    status.replaceChildren(element("p", { className: "muted" }, "Loading active sessions…"));
    try {
      const result = await ctx.api.request("/api/v1/auth/sessions");
      render(result.sessions);
      status.replaceChildren();
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true })) status.replaceChildren(message(error.message));
    } finally {
      refreshButton.disabled = false;
    }
  }

  function render(sessions) {
    const body = element("tbody");
    for (const session of sessions) {
      const revoke = button("Revoke", () => void revokeSession(session), {
        kind: "danger",
        title: session.current ? "Sign out to end the current session" : "Revoke this session",
      });
      revoke.disabled = session.current;
      body.append(element("tr", {},
        element("td", {}, session.current ? "This session" : "Other session"),
        element("td", {}, new Date(session.created_at).toLocaleString()),
        element("td", {}, new Date(session.expires_at).toLocaleString()),
        element("td", {}, revoke),
      ));
    }
    if (sessions.length === 0) {
      body.append(element("tr", {}, element("td", { colspan: "4", className: "empty" }, "No active sessions.")));
    }
    inventory.replaceChildren(element("table", { className: "data-table" },
      element("thead", {}, element("tr", {},
        element("th", { scope: "col" }, "Session"),
        element("th", { scope: "col" }, "Signed in"),
        element("th", { scope: "col" }, "Expires"),
        element("th", { scope: "col" }, "Action"),
      )), body));
  }

  async function revokeSession(session) {
    if (!await confirmDialog({
      title: "Revoke session",
      text: "This signs out the selected session immediately. Its user will need to sign in again.",
      confirm: "Revoke session",
      danger: true,
    })) return;
    try {
      await ctx.api.request(`/api/v1/auth/sessions/${encodeURIComponent(session.id)}`, { method: "DELETE" });
      toast("Session revoked.");
      await refresh();
    } catch (error) {
      if (!ctx.handleError(error, { quiet: true })) toast(error.message, "error");
    }
  }

  void refresh();
  return { element: page, update() {} };
}
