// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

import { apiRequest, apiPost } from "./api.js";
import { canRole, formatGuestBanner } from "./share.js";

const APP_SANDBOX = "allow-scripts allow-forms allow-downloads allow-popups allow-same-origin";

export function createLiveAppCanvas({ jobId, el, session, onShareApp, onAvailabilityChange }) {
  let available = false;
  let version = 0;
  let checkTimer = null;

  const titleEl = el("h3", { className: "detail-objective", "data-testid": "live-app-title" }, "Live App");
  const modeBadgeEl = el("span", { className: "badge status-achieved", "data-testid": "live-app-mode" }, "static");
  const appBase = `/apps/${encodeURIComponent(jobId)}/`;
  const iframeEl = el("iframe", {
    className: "live-app-frame",
    "data-testid": "live-app-frame",
    title: "Live Sandbox App",
    sandbox: APP_SANDBOX,
    referrerpolicy: "no-referrer",
  });

  function reloadFrame() {
    if (!available) return;
    version += 1;
    iframeEl.src = `${appBase}?_r=${version}`;
  }

  const reloadBtn = el("button", {
    className: "btn btn-secondary",
    type: "button",
    "data-testid": "live-app-reload",
    onclick: () => reloadFrame(),
  }, "Reload");
  const openTabLink = el("a", {
    className: "btn btn-secondary",
    href: appBase,
    target: "_blank",
    rel: "noopener noreferrer",
    "data-testid": "live-app-open-tab",
  }, "Open in tab");
  const shareAppBtn = canRole(session, "share") ? el("button", {
    className: "btn",
    type: "button",
    "data-testid": "live-app-share-btn",
    onclick: () => onShareApp?.(),
  }, "Share App") : null;

  const toolbarEl = el("div", { className: "detail-header-top live-app-toolbar", "data-testid": "live-app-toolbar" },
    titleEl, modeBadgeEl, reloadBtn, openTabLink, shareAppBtn
  );
  const panel = el("div", { className: "card live-app-panel", "data-testid": "live-app-panel", hidden: true },
    toolbarEl,
    iframeEl
  );

  async function check({ refreshIfAvailable = false } = {}) {
    try {
      const info = await apiRequest(`/v1/jobs/${encodeURIComponent(jobId)}/app-info`);
      const nextAvail = Boolean(info && info.available);
      if (nextAvail) {
        titleEl.textContent = info.title || "Live App";
        modeBadgeEl.textContent = info.mode === "port" && info.port ? `port ${info.port}` : "static";
      }
      const becameAvailable = nextAvail && !available;
      available = nextAvail;
      panel.hidden = !available;
      onAvailabilityChange?.(available, info);
      if (becameAvailable || (available && refreshIfAvailable)) {
        reloadFrame();
      }
    } catch {
      // Ignore transient app-info errors while sandbox starts or suspends.
    }
  }

  function scheduleCheck(refreshIfAvailable = true) {
    if (checkTimer) clearTimeout(checkTimer);
    checkTimer = setTimeout(() => {
      checkTimer = null;
      check({ refreshIfAvailable });
    }, 180);
  }

  function destroy() {
    if (checkTimer) { clearTimeout(checkTimer); checkTimer = null; }
  }

  return { panel, iframeEl, check, scheduleCheck, reloadFrame, isAvailable: () => available, destroy };
}

export async function renderAppOnlyView(root, jobId, session, el, setActiveStream) {
  const [detail, info] = await Promise.all([
    apiRequest(`/v1/jobs/${encodeURIComponent(jobId)}`).catch(() => ({ spec: { objective: jobId }, status: "running" })),
    apiRequest(`/v1/jobs/${encodeURIComponent(jobId)}/app-info?wake=1`).catch(() => ({ available: true, title: "Live App" })),
  ]);

  const appBase = `/apps/${encodeURIComponent(jobId)}/`;
  let version = 1;
  const iframeEl = el("iframe", {
    className: "live-app-frame app-only-frame",
    "data-testid": "live-app-frame",
    title: info?.title || "Live Sandbox App",
    src: appBase,
    sandbox: APP_SANDBOX,
    referrerpolicy: "no-referrer",
  });
  const reloadFrame = () => { version += 1; iframeEl.src = `${appBase}?_r=${version}`; };

  const titleEl = el("h2", { className: "detail-objective", "data-testid": "app-only-title" }, info?.title || detail?.spec?.objective || "Live App");
  const badgeEl = el("span", { className: "badge guest-role-badge", "data-testid": "guest-role-badge" }, formatGuestBanner(session));
  const reloadBtn = el("button", { className: "btn btn-secondary", type: "button", "data-testid": "live-app-reload", onclick: reloadFrame }, "Reload");
  const fullLink = el("a", { className: "btn btn-secondary", href: appBase, target: "_blank", rel: "noopener noreferrer", "data-testid": "live-app-open-tab" }, "Open in tab");

  const canTweak = canRole(session, "message");
  let drawerOpen = false;
  const statusNoteEl = el("p", { className: "muted", "data-testid": "app-only-tweak-status", hidden: true });
  const errEl = el("p", { className: "error-text", "data-testid": "app-only-tweak-error", hidden: true });
  const inputEl = el("textarea", {
    className: "input composer-textarea",
    rows: 2,
    placeholder: "Ask the agent to tweak this app…",
    "data-testid": "app-only-tweak-input",
  });
  const sendBtn = el("button", { className: "btn", type: "submit", "data-testid": "app-only-tweak-submit" }, "Send to agent");

  let es = null;
  function ensureSSE() {
    if (!canTweak || es) return;
    es = new EventSource(`/v1/jobs/${encodeURIComponent(jobId)}/events`);
    const onRefresh = () => {
      statusNoteEl.textContent = "Agent updated app — preview reloaded.";
      statusNoteEl.hidden = false;
      reloadFrame();
    };
    es.addEventListener("turn_end", onRefresh);
    es.addEventListener("job_done", onRefresh);
  }

  const tweakForm = el("form", {
    className: "app-only-tweak-form",
    "data-testid": "app-only-tweak-form",
    onsubmit: async (e) => {
      e.preventDefault();
      const text = inputEl.value.trim();
      if (!text) return;
      errEl.hidden = true;
      sendBtn.disabled = inputEl.disabled = true;
      statusNoteEl.textContent = "Sending request to agent…";
      statusNoteEl.hidden = false;
      try {
        ensureSSE();
        await apiPost(`/v1/jobs/${encodeURIComponent(jobId)}/messages`, { text });
        inputEl.value = "";
        statusNoteEl.textContent = "Agent is updating the app…";
      } catch (err) {
        errEl.textContent = err.message || "Request failed";
        errEl.hidden = false;
      } finally {
        sendBtn.disabled = inputEl.disabled = false;
      }
    },
  }, inputEl, el("div", { className: "composer-actions" }, sendBtn), statusNoteEl, errEl);

  const tweakDrawer = canTweak ? el("div", { className: "card app-only-tweak-drawer", "data-testid": "app-only-tweak-drawer", hidden: true },
    el("div", { className: "detail-header-top" },
      el("h3", { className: "detail-objective" }, "Ask Agent to tweak"),
      el("button", { className: "btn btn-secondary", type: "button", onclick: () => { drawerOpen = false; tweakDrawer.hidden = true; } }, "Close")
    ),
    tweakForm
  ) : null;

  const tweakBtn = canTweak ? el("button", {
    className: "btn",
    type: "button",
    "data-testid": "app-only-tweak-btn",
    onclick: () => {
      drawerOpen = !drawerOpen;
      tweakDrawer.hidden = !drawerOpen;
      if (drawerOpen) inputEl.focus();
    },
  }, "Ask Agent to tweak") : null;

  setActiveStream?.({ close: () => { if (es) { es.close(); es = null; } } });

  root.replaceChildren(el("section", { className: "app-only-view", "data-testid": "app-only-view" },
    el("div", { className: "card app-only-bar", "data-testid": "app-only-bar" },
      el("div", { className: "detail-header-top" }, titleEl, badgeEl, reloadBtn, fullLink, tweakBtn)
    ),
    tweakDrawer,
    iframeEl
  ));
}
