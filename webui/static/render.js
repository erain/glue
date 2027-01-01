// Pure DOM, formatting, unified-diff, markdown, and command helpers for Glue WebUI.

export const TRUNCATE_LIMIT = 4096;
export const GOAL_PHASES = new Set(["planner", "maker", "checker"]);

export const isActiveStatus = (st) => st === "created" || st === "running" || st === "waiting_for_input" || st === "suspended";
export const formatStatusLabel = (st) => (st === "suspended" ? "Suspended – waiting for you" : st);

export function formatWorkspaceStatus(st, reason, mode, waking = false) {
  if (waking) return "Waking workspace…";
  if (st === "waiting_for_input" && reason === "awaiting_turn") return "Ready for your message";
  if (st === "suspended" && (reason === "awaiting_turn" || (mode === "interactive" && (!reason || reason === "waiting_for_input")))) return "Suspended (wakes on message)";
  return "";
}

export function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "className") node.className = v;
    else if (k === "textContent") node.textContent = String(v);
    else if (k === "hidden") node.hidden = Boolean(v);
    else if (k.startsWith("on") && typeof v === "function") node.addEventListener(k.slice(2).toLowerCase(), v);
    else node.setAttribute(k, String(v));
  }
  for (const child of children.flat()) {
    if (child === undefined || child === null || child === false) continue;
    node.appendChild(typeof child === "string" ? document.createTextNode(child) : child);
  }
  return node;
}

export const makePhaseBadge = (phase) => (GOAL_PHASES.has(phase) ? el("span", { className: `badge phase-badge phase-${phase}`, "data-testid": "phase-badge", "data-phase": phase }, phase) : null);
export const shortSHA = (sha) => (sha ? String(sha).slice(0, 12) : "—");
export const truncate = (s, max = 80) => (!s ? "" : s.length > max ? s.slice(0, max - 1) + "…" : s);

export const formatRepo = (spec) => {
  const base = spec?.repo?.url || spec?.repo?.path || "—";
  return spec?.repo?.base_ref ? `${base}@${spec.repo.base_ref}` : base;
};
export const formatModel = (spec) => [spec?.provider, spec?.model].filter(Boolean).join("/") || "default";
export const formatUsage = (u) => `${u?.total_tokens || 0} tok (${u?.input_tokens || 0} in / ${u?.output_tokens || 0} out)`;
export const formatTime = (iso) => (iso ? new Date(iso).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : "—");

export function formatJSON(val) {
  if (val === undefined || val === null || val === "") return "";
  if (typeof val === "string") {
    try { return JSON.stringify(JSON.parse(val), null, 2); } catch { return val; }
  }
  try { return JSON.stringify(val, null, 2); } catch { return String(val); }
}

export function formatCostUSD(usage, pricingOverride) {
  if (typeof pricingOverride === "number" && pricingOverride >= 0) return `$${pricingOverride.toFixed(4)}`;
  let p = pricingOverride || (typeof window !== "undefined" ? window.GLUE_PRICING : null);
  if (!p) {
    try { p = JSON.parse(window.localStorage.getItem("glue_pricing") || "null"); } catch { p = null; }
  }
  if (!p || typeof p !== "object") return "";
  const inR = Number(p.input_usd_per_million ?? p.input ?? 0), outR = Number(p.output_usd_per_million ?? p.output ?? 0);
  const crR = Number(p.cache_read_usd_per_million ?? p.cache_read ?? 0), cwR = Number(p.cache_write_usd_per_million ?? p.cache_write ?? 0);
  if (!inR && !outR && !crR && !cwR) return "";
  const cost = ((usage?.input_tokens || 0) * inR + (usage?.output_tokens || 0) * outR + (usage?.cache_read_tokens || 0) * crR + (usage?.cache_write_tokens || 0) * cwR) / 1e6;
  return `$${cost.toFixed(4)}`;
}

export function renderTruncatedResult(container, fullText) {
  const text = String(fullText || "");
  const pre = el("pre", { className: "pre-wrap tool-output", "data-testid": "tool-output" });
  if (text.length > TRUNCATE_LIMIT) {
    pre.textContent = text.slice(0, TRUNCATE_LIMIT) + "\n… [truncated]";
    const btn = el("button", { className: "btn-link show-more", type: "button", "data-testid": "tool-show-more", onclick: () => { pre.textContent = text; btn.remove(); } }, `Show more (${text.length - TRUNCATE_LIMIT} more chars)`);
    container.replaceChildren(el("div", { className: "tool-label" }, "Result"), pre, btn);
  } else {
    pre.textContent = text || "(empty)";
    container.replaceChildren(el("div", { className: "tool-label" }, "Result"), pre);
  }
}

export function formatToolSummary(name, rawArgs) {
  let args = rawArgs, arg = "";
  if (typeof rawArgs === "string") { try { args = JSON.parse(rawArgs); } catch { args = null; } }
  if (args && typeof args === "object") {
    if (Array.isArray(args.argv) && args.argv.length) arg = args.argv.map(String).join(" ");
    else for (const k of ["path", "pattern", "query", "command", "url", "name", "question"]) if (typeof args[k] === "string" && args[k]) { arg = args[k]; break; }
  }
  arg = truncate(arg.replace(/\s+/g, " ").trim(), 90);
  return arg ? `${name} ${arg}` : name;
}

export const formatActivity = (a) => [a?.phase, a?.model_turns > 0 ? `turn ${a.model_turns}` : "", a?.last_tool].filter(Boolean).join(" · ");

export function parseUnifiedDiff(raw) {
  const files = [];
  let cur = null, inHunk = false, inBin = false;
  for (const line of String(raw || "").replace(/\r\n/g, "\n").replace(/\n$/, "").split("\n")) {
    if (line.startsWith("diff --git ")) {
      const m = line.match(/^diff --git a\/(.+?) b\/(.+)$/);
      files.push(cur = { path: m ? m[2] : line.slice(11), additions: 0, deletions: 0, binary: false, lines: [] });
      inHunk = inBin = false;
    } else if (!cur) continue;
    else if (!inHunk && line.startsWith("--- a/") && cur.path === "/dev/null") cur.path = line.slice(6);
    else if (!inHunk && line.startsWith("+++ b/")) cur.path = line.slice(6);
    else if (!inHunk && (line.startsWith("+++ /dev/null") || line.startsWith("--- ") || line.startsWith("index "))) continue;
    else if (!inHunk && (line.startsWith("GIT binary patch") || line.startsWith("Binary files "))) cur.binary = inBin = true;
    else if (inBin) continue;
    else if (line.startsWith("@@")) { inHunk = true; cur.lines.push({ type: "hunk", text: line }); }
    else if (inHunk && line.startsWith("+")) { cur.additions++; cur.lines.push({ type: "add", text: line }); }
    else if (inHunk && line.startsWith("-")) { cur.deletions++; cur.lines.push({ type: "del", text: line }); }
    else if (inHunk) cur.lines.push({ type: line.startsWith("\\") ? "meta" : "ctx", text: line });
    else if (line) cur.lines.push({ type: "meta", text: line });
  }
  return files;
}

export function renderDiffFiles(bodyEl, summaryEl, raw) {
  const files = parseUnifiedDiff(raw);
  if (!files.length) {
    if (summaryEl) summaryEl.textContent = "0 files";
    bodyEl.replaceChildren(el("p", { className: "muted", "data-testid": "diff-empty" }, "No workspace changes yet."));
    return;
  }
  const addTot = files.reduce((n, f) => n + f.additions, 0), delTot = files.reduce((n, f) => n + f.deletions, 0);
  if (summaryEl) summaryEl.textContent = `${files.length} ${files.length === 1 ? "file" : "files"} · +${addTot} -${delTot}`;
  const sections = files.map((f, idx) => el("details", { className: "diff-file", "data-testid": "diff-file", "data-file-path": f.path, ...(idx < 10 ? { open: "open" } : {}) },
    el("summary", { className: "tool-summary diff-file-header", "data-testid": "diff-file-summary" }, el("span", { "data-testid": "diff-file-path" }, f.path), el("span", { className: "diff-counts" }, el("span", { className: "diff-stat-add" }, `+${f.additions}`), " ", el("span", { className: "diff-stat-del" }, `-${f.deletions}`))),
    el("div", { className: "diff-hunks", "data-testid": "diff-hunks" }, f.binary && !f.lines.length ? el("div", { className: "diff-line diff-meta" }, "Binary file changed") : f.lines.map((ln) => el("div", { className: `diff-line diff-${ln.type}`, "data-testid": `diff-line-${ln.type}` }, ln.text)))
  ));
  bodyEl.replaceChildren(el("div", { className: "diff-nav", "data-testid": "diff-file-nav" }, ...files.map((f, idx) => el("button", { className: "btn-link diff-chip", type: "button", "data-testid": "diff-file-chip", "data-file-path": f.path, onclick: () => { sections[idx].open = true; sections[idx].scrollIntoView({ block: "nearest" }); } }, `${f.path} (+${f.additions} -${f.deletions})`))), ...sections);
}

function renderInlineNodes(str) {
  const nodes = [], re = /`([^`\n]+)`/g;
  let last = 0, m;
  while ((m = re.exec(str))) {
    if (m.index > last) nodes.push(str.slice(last, m.index));
    nodes.push(el("code", { className: "inline-code", "data-testid": "inline-code" }, m[1]));
    last = re.lastIndex;
  }
  if (last < str.length) nodes.push(str.slice(last));
  return nodes;
}

export function renderFormattedText(container, text) {
  const src = String(text || "").replace(/\r\n/g, "\n"), out = [], re = /```([^\n`]*)\n([\s\S]*?)(?:```|$)/g;
  let last = 0, m;
  const pushProse = (s) => {
    const trimmed = s.replace(/^\n+|\n+$/g, "");
    if (trimmed) out.push(el("p", { className: "assistant-para" }, ...renderInlineNodes(trimmed)));
  };
  while ((m = re.exec(src))) {
    if (m.index > last) pushProse(src.slice(last, m.index));
    const lang = m[1].trim();
    out.push(el("pre", { className: "pre-wrap code-block", "data-testid": "code-block", ...(lang ? { "data-lang": lang } : {}) }, el("code", {}, m[2].replace(/\n$/, ""))));
    last = re.lastIndex;
  }
  if (last < src.length) pushProse(src.slice(last));
  container.replaceChildren(...out);
}

export function splitCommand(line) {
  const args = [];
  let cur = "", inArg = false, q = "";
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (q === "'") { if (c === "'") q = ""; else cur += c; }
    else if (q === '"') {
      if (c === '"') q = "";
      else if (c === "\\" && i + 1 < line.length && (line[i + 1] === '"' || line[i + 1] === "\\")) cur += line[++i];
      else cur += c;
    } else if (c === "'" || c === '"') { q = c; inArg = true; }
    else if (c === "\\" && i + 1 < line.length) { cur += line[++i]; inArg = true; }
    else if (/\s/.test(c)) { if (inArg) { args.push(cur); cur = ""; inArg = false; } }
    else { cur += c; inArg = true; }
  }
  if (q) throw new Error(`Unterminated ${q} quote in verify command`);
  if (inArg) args.push(cur);
  return args;
}
