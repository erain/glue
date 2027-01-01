// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

import { apiRequest, apiPost, apiDelete } from "./api.js";

const ROLE_LABELS = {
  owner: "Owner",
  viewer: "Viewer",
  participant: "Participant",
  editor: "Editor",
};

export function isGuestSession(session) {
  return Boolean(session && session.scoped_job_id);
}

export function effectiveRole(session) {
  if (!session) return "viewer";
  if (session.scoped_job_id) return session.role || "viewer";
  return session.role || "owner";
}

export function formatGuestBanner(session) {
  const role = ROLE_LABELS[effectiveRole(session)] || "Viewer";
  const scope = session?.app_only ? "app-only" : "shared";
  return `Viewing as ${role} (${scope})`;
}

export function canRole(session, action) {
  const role = effectiveRole(session);
  const guest = isGuestSession(session);
  if (!guest) return true;
  if (session?.app_only) {
    if (action === "message" || action === "answer") return role === "participant" || role === "editor";
    return false;
  }
  switch (action) {
    case "share":
    case "manage_jobs":
    case "purge":
      return false;
    case "approve":
    case "promote":
    case "continue":
    case "pr":
    case "cancel":
      return role === "editor";
    case "message":
    case "answer":
      return role === "participant" || role === "editor";
    default:
      return false;
  }
}

export function createShareWidget(jobId, el) {
  let open = false;
  let loaded = false;

  const roleSelect = el("select", { className: "select", "data-testid": "share-role" },
    el("option", { value: "viewer" }, "Viewer (read-only)"),
    el("option", { value: "participant", selected: "selected" }, "Participant (chat & interact)"),
    el("option", { value: "editor" }, "Editor (approve, PR, cancel)")
  );
  const ttlSelect = el("select", { className: "select", "data-testid": "share-ttl" },
    el("option", { value: "24h", selected: "selected" }, "Expires in 24h"),
    el("option", { value: "1h" }, "Expires in 1h"),
    el("option", { value: "168h" }, "Expires in 7 days"),
    el("option", { value: "" }, "No expiry")
  );
  const labelInput = el("input", { className: "input", type: "text", placeholder: "Label (e.g. Alex review)", "data-testid": "share-label" });
  const appOnlyInput = el("input", { type: "checkbox", "data-testid": "share-app-only" });
  const appOnlyLabel = el("label", { className: "share-check" }, appOnlyInput, " App only (hide code & diffs)");
  const createBtn = el("button", { className: "btn", type: "submit", "data-testid": "share-create-submit" }, "Create link");
  const errEl = el("p", { className: "error-text", "data-testid": "share-error", hidden: true });

  const createdUrlEl = el("code", { className: "share-url-code", "data-testid": "share-created-url" });
  const copyBtn = el("button", { className: "btn btn-secondary", type: "button", "data-testid": "share-copy-btn", onclick: async () => {
    const url = createdUrlEl.textContent || "";
    if (!url) return;
    try { await navigator.clipboard?.writeText(url); copyBtn.textContent = "Copied!"; setTimeout(() => { copyBtn.textContent = "Copy link"; }, 1500); }
    catch { copyBtn.textContent = "Copy failed"; }
  } }, "Copy link");
  const createdBannerEl = el("div", { className: "pending-banner share-created", "data-testid": "share-created-banner", hidden: true },
    el("strong", {}, "Share link ready (shown once):"),
    el("div", { className: "share-created-row" }, createdUrlEl, copyBtn)
  );

  const listEl = el("div", { className: "shares-list", "data-testid": "shares-list" });

  async function loadShares() {
    errEl.hidden = true;
    try {
      const data = await apiRequest(`/v1/jobs/${encodeURIComponent(jobId)}/shares`);
      const shares = data.shares || [];
      if (!shares.length) {
        listEl.replaceChildren(el("p", { className: "muted", "data-testid": "shares-empty" }, "No active share links yet."));
        return;
      }
      listEl.replaceChildren(...shares.map((sh) => {
        const revoked = Boolean(sh.revoked_at);
        const expired = !revoked && sh.expires_at && new Date(sh.expires_at).getTime() <= Date.now();
        const stateText = revoked ? "revoked" : expired ? "expired" : "active";
        const revokeBtn = !revoked ? el("button", {
          className: "btn btn-danger", type: "button", "data-testid": "share-revoke-btn",
          onclick: async () => {
            revokeBtn.disabled = true;
            try { await apiDelete(`/v1/jobs/${encodeURIComponent(jobId)}/shares/${encodeURIComponent(sh.id)}`); await loadShares(); }
            catch (e) { errEl.textContent = e.message || "Revoke failed"; errEl.hidden = false; revokeBtn.disabled = false; }
          },
        }, "Revoke") : null;
        return el("div", { className: "share-row", "data-testid": "share-row", "data-share-id": sh.id, "data-share-state": stateText },
          el("span", { className: `badge status-${revoked || expired ? "canceled" : "achieved"}`, "data-testid": "share-row-role" }, sh.role),
          el("span", { className: "muted" }, sh.app_only ? "app-only" : "workspace"),
          el("span", { className: "share-row-label" }, sh.label || sh.id),
          el("span", { className: "muted", "data-testid": "share-row-state" }, stateText),
          revokeBtn
        );
      }));
    } catch (e) {
      errEl.textContent = e.message || "Failed to load shares";
      errEl.hidden = false;
    }
  }

  const formEl = el("form", {
    className: "share-form", "data-testid": "share-form",
    onsubmit: async (e) => {
      e.preventDefault();
      errEl.hidden = true;
      createBtn.disabled = true;
      try {
        const created = await apiPost(`/v1/jobs/${encodeURIComponent(jobId)}/shares`, {
          role: roleSelect.value,
          label: labelInput.value.trim(),
          ttl: ttlSelect.value,
          app_only: appOnlyInput.checked,
        });
        const fullUrl = created.url || `${window.location.origin}/s/${created.token || ""}`;
        createdUrlEl.textContent = fullUrl;
        createdBannerEl.hidden = false;
        labelInput.value = "";
        await loadShares();
      } catch (err) {
        errEl.textContent = err.message || "Failed to create share link";
        errEl.hidden = false;
      } finally {
        createBtn.disabled = false;
      }
    },
  },
    el("div", { className: "share-controls" }, roleSelect, ttlSelect, labelInput),
    el("div", { className: "share-controls" }, appOnlyLabel, createBtn),
    errEl
  );

  const drawer = el("div", { className: "card share-drawer", "data-testid": "share-drawer", hidden: true },
    el("div", { className: "detail-header-top" }, el("h3", { className: "detail-objective" }, "Share workspace"), el("button", { className: "btn btn-secondary", type: "button", "data-testid": "share-close-btn", onclick: () => { open = false; drawer.hidden = true; } }, "Close")),
    el("p", { className: "muted" }, "Invite collaborators with a zero-account link. Revoking a link locks out guests immediately."),
    formEl,
    createdBannerEl,
    listEl
  );

  const button = el("button", {
    className: "btn btn-secondary", type: "button", "data-testid": "share-btn",
    onclick: () => {
      open = !open;
      drawer.hidden = !open;
      if (open && !loaded) { loaded = true; loadShares(); }
    },
  }, "Share");

  function openAppOnly() {
    appOnlyInput.checked = true;
    open = true;
    drawer.hidden = false;
    if (!loaded) { loaded = true; loadShares(); }
    drawer.scrollIntoView({ block: "nearest" });
  }

  return { button, drawer, loadShares, openAppOnly };
}
