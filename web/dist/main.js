// src/api.ts
async function request(method, url, body) {
  const res = await fetch(url, {
    method,
    credentials: "same-origin",
    headers: body !== void 0 ? { "Content-Type": "application/json" } : void 0,
    body: body !== void 0 ? JSON.stringify(body) : void 0
  });
  const text = await res.text();
  let data = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const msg = data && typeof data.error === "string" ? data.error : `${res.status} ${res.statusText}`;
    throw new Error(msg);
  }
  return data;
}
var Api = class {
  constructor(sessionId) {
    this.sessionId = sessionId;
  }
  get sessionIdValue() {
    return this.sessionId;
  }
  async getSession() {
    return request("GET", "/api/session");
  }
  async getDocument() {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/document`);
  }
  async getThreads() {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/threads`);
  }
  async createComment(start, end, comment) {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/threads`, { start, end, comment });
  }
  async reply(threadId, comment, selection) {
    return request("POST", `/api/threads/${encodeURIComponent(threadId)}/replies`, { comment, selection });
  }
  async reanchor(threadId, start, end) {
    return request("POST", `/api/threads/${encodeURIComponent(threadId)}/anchor`, { start, end });
  }
  async setThreadStatus(threadId, status) {
    return request("PATCH", `/api/threads/${encodeURIComponent(threadId)}`, { status });
  }
  async editQueueComment(itemId, comment) {
    await request("PATCH", `/api/queue-items/${encodeURIComponent(itemId)}`, { comment });
  }
  async retryQueueItem(itemId) {
    await request("POST", `/api/queue-items/${encodeURIComponent(itemId)}/retry`);
  }
  async respondPermission(itemId, allow) {
    await request("POST", `/api/queue-items/${encodeURIComponent(itemId)}/permission`, { allow });
  }
  async getRevisions() {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions`);
  }
  async getRevision(revId) {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions/${encodeURIComponent(revId)}`);
  }
  async restoreRevision(revId) {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions/${encodeURIComponent(revId)}/restore`);
  }
  async getAgent() {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent`);
  }
  async setAgentModel(selection) {
    return request("PUT", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent/model`, selection);
  }
  async compactSession() {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent/compact`, {});
  }
};

// src/sourceMap.ts
var textEncoder = new TextEncoder();
var utf8LenCache = /* @__PURE__ */ new Map();
function codePointUtf8Len(cp) {
  if (cp < 128) return 1;
  if (cp < 2048) return 2;
  if (cp < 65536) return 3;
  return 4;
}
function utf8ByteLength(text) {
  return textEncoder.encode(text).length;
}
function leafUtf8Length(leaf) {
  let n = utf8LenCache.get(leaf);
  if (n === void 0) {
    n = utf8ByteLength(leaf.text);
    utf8LenCache.set(leaf, n);
  }
  return n;
}
function jsOffsetToUtf8Byte(text, jsOffset) {
  const target = Math.max(0, Math.min(jsOffset, text.length));
  let js = 0;
  let bytes = 0;
  for (const ch of text) {
    if (js >= target) break;
    const len = ch.length;
    if (js + len > target) break;
    bytes += codePointUtf8Len(ch.codePointAt(0));
    js += len;
  }
  return bytes;
}
function utf8ByteToJsOffset(text, byteOffset) {
  const target = Math.max(0, byteOffset);
  let js = 0;
  let bytes = 0;
  for (const ch of text) {
    if (bytes >= target) break;
    const len = codePointUtf8Len(ch.codePointAt(0));
    if (bytes + len > target) break;
    bytes += len;
    js += ch.length;
  }
  return js;
}
function interpolate(x, inA, inB, outA, outB) {
  if (inB === inA) return outA;
  const off = x - inA;
  const ratio = (outB - outA) / (inB - inA);
  return Math.max(outA, Math.min(outB, outA + Math.round(off * ratio)));
}
function renderedByteToSource(leaf, rByte, preferEnd) {
  const total = leafUtf8Length(leaf);
  const r = Math.max(0, Math.min(rByte, total));
  if (leaf.runs.length === 0) return leaf.srcStart;
  for (let i = 0; i < leaf.runs.length; i++) {
    const run = leaf.runs[i];
    if (r > run.rStart && r < run.rEnd) {
      return interpolate(r, run.rStart, run.rEnd, run.sStart, run.sEnd);
    }
    if (r === run.rStart) {
      if (!preferEnd) return run.sStart;
      return i > 0 ? leaf.runs[i - 1].sEnd : run.sStart;
    }
    if (r === run.rEnd) {
      if (preferEnd) return run.sEnd;
      return i + 1 < leaf.runs.length ? leaf.runs[i + 1].sStart : run.sEnd;
    }
  }
  return r <= 0 ? leaf.srcStart : leaf.srcEnd;
}
function leafOffsetToSource(leaf, jsOffset, preferEnd) {
  const rByte = jsOffsetToUtf8Byte(leaf.text, jsOffset);
  return renderedByteToSource(leaf, rByte, preferEnd);
}
function sourceToRenderedByte(leaf, srcByte, preferEnd) {
  if (leaf.runs.length === 0) return 0;
  if (srcByte <= leaf.runs[0].sStart) return leaf.runs[0].rStart;
  const last = leaf.runs[leaf.runs.length - 1];
  if (srcByte >= last.sEnd) return last.rEnd;
  for (let i = 0; i < leaf.runs.length; i++) {
    const run = leaf.runs[i];
    if (srcByte < run.sStart) return run.rStart;
    if (srcByte === run.sStart) return run.rStart;
    if (srcByte > run.sStart && srcByte < run.sEnd) {
      return interpolate(srcByte, run.sStart, run.sEnd, run.rStart, run.rEnd);
    }
    if (srcByte === run.sEnd) {
      if (preferEnd) return run.rEnd;
      if (i + 1 < leaf.runs.length && leaf.runs[i + 1].sStart === srcByte) continue;
      return run.rEnd;
    }
  }
  return last.rEnd;
}
function makeContext(article2, map) {
  const leavesById = /* @__PURE__ */ new Map();
  for (const l of map.leaves) leavesById.set(l.id, l);
  const blocksById = /* @__PURE__ */ new Map();
  for (const b of map.blocks) blocksById.set(b.id, b);
  const spansById = /* @__PURE__ */ new Map();
  article2.querySelectorAll("[data-leaf]").forEach((el2) => {
    const id = el2.dataset.leaf;
    if (id) spansById.set(id, el2);
  });
  return { article: article2, map, leavesById, blocksById, spansById };
}
function offsetWithinSpan(span, node, offset) {
  if (span === node) {
    let len2 = 0;
    let idx = 0;
    for (const child of Array.from(span.childNodes)) {
      if (idx >= offset) break;
      if (child.nodeType === Node.TEXT_NODE) len2 += child.data.length;
      else len2 += (child.textContent || "").length;
      idx++;
    }
    return len2;
  }
  const walker = document.createTreeWalker(span, NodeFilter.SHOW_TEXT);
  let len = 0;
  let n = walker.nextNode();
  while (n) {
    if (n === node) return len + offset;
    len += n.data.length;
    n = walker.nextNode();
  }
  try {
    const r = document.createRange();
    r.selectNodeContents(span);
    r.setEnd(node, offset);
    return r.toString().length;
  } catch {
    return len;
  }
}
function firstTextNode(el2) {
  if (!el2) return null;
  const walker = document.createTreeWalker(el2, NodeFilter.SHOW_TEXT);
  return walker.nextNode();
}
function endpointToLeaf(article2, map, node, offset, isEnd) {
  const ctx = makeContext(article2, map);
  const element = node.nodeType === Node.TEXT_NODE ? node.parentElement : node;
  const inside = element ? element.closest("[data-leaf]") : null;
  if (inside && article2.contains(inside)) {
    const leaf2 = inside.dataset.leaf ? ctx.leavesById.get(inside.dataset.leaf) : void 0;
    if (leaf2) {
      return { leaf: leaf2, jsOffset: offsetWithinSpan(inside, node, offset) };
    }
  }
  const spans = Array.from(article2.querySelectorAll("[data-leaf]"));
  let before = null;
  let after = null;
  const refNode = node.nodeType === Node.TEXT_NODE ? node : node;
  for (const sp of spans) {
    if (sp === refNode || sp.contains(refNode)) continue;
    const pos = sp.compareDocumentPosition(refNode);
    if (pos & Node.DOCUMENT_POSITION_FOLLOWING) {
      before = sp;
    } else if (pos & Node.DOCUMENT_POSITION_PRECEDING) {
      if (!after) after = sp;
    }
  }
  const chosen = isEnd ? before || after : after || before;
  if (!chosen) return null;
  const leaf = chosen.dataset.leaf ? ctx.leavesById.get(chosen.dataset.leaf) : void 0;
  if (!leaf) return null;
  const atEnd = chosen === before && (isEnd || !after);
  return { leaf, jsOffset: atEnd ? leaf.text.length : 0 };
}
function selectionToSource(article2, map, range) {
  if (range.collapsed) return null;
  const ctx = makeContext(article2, map);
  const s = endpointToLeaf(article2, map, range.startContainer, range.startOffset, false);
  const e = endpointToLeaf(article2, map, range.endContainer, range.endOffset, true);
  if (!s || !e) return null;
  const startSrc = leafOffsetToSource(s.leaf, s.jsOffset, false);
  const endSrc = leafOffsetToSource(e.leaf, e.jsOffset, true);
  if (s.leaf.block && e.leaf.block && s.leaf.block !== e.leaf.block) {
    const bs = ctx.blocksById.get(s.leaf.block);
    const be = ctx.blocksById.get(e.leaf.block);
    if (bs && be) {
      if (bs.index <= be.index) return { start: bs.srcStart, end: be.srcEnd };
      return { start: be.srcStart, end: bs.srcEnd };
    }
  }
  if (endSrc <= startSrc) return null;
  return { start: startSrc, end: endSrc };
}
function pointToSource(article2, map, node, offset) {
  const p = endpointToLeaf(article2, map, node, offset, false);
  if (!p) return null;
  return leafOffsetToSource(p.leaf, p.jsOffset, false);
}
function sourceRangeToDomRanges(article2, map, start, end) {
  const ctx = makeContext(article2, map);
  const out = [];
  if (end <= start) return out;
  for (const leaf of map.leaves) {
    if (leaf.srcEnd <= start || leaf.srcStart >= end) continue;
    const localStart = Math.max(start, leaf.srcStart);
    const localEnd = Math.min(end, leaf.srcEnd);
    if (localEnd <= localStart) continue;
    const rStart = sourceToRenderedByte(leaf, localStart, false);
    const rEnd = sourceToRenderedByte(leaf, localEnd, true);
    if (rEnd <= rStart) continue;
    const jsStart = utf8ByteToJsOffset(leaf.text, rStart);
    const jsEnd = utf8ByteToJsOffset(leaf.text, rEnd);
    if (jsEnd <= jsStart) continue;
    const span = ctx.spansById.get(leaf.id);
    const tn = firstTextNode(span || null);
    if (!tn) continue;
    const range = document.createRange();
    const len = tn.data.length;
    const a = Math.max(0, Math.min(jsStart, len));
    const b = Math.max(0, Math.min(jsEnd, len));
    if (b <= a) continue;
    range.setStart(tn, a);
    range.setEnd(tn, b);
    out.push(range);
  }
  return out;
}

// src/main.ts
var COLORS = ["#0065ff", "#8739b1", "#23a675", "#ff6b57", "#08b1ff", "#d97706", "#db2777", "#4f46e5"];
var state;
var article;
var docScroll;
var popover;
var modal;
var modalTitle;
var modalBody;
var highlightStyle;
var toastEl;
var tooltip;
var rail;
var agentPanel;
var agentControlBusy = false;
function $(id) {
  const el2 = document.getElementById(id);
  if (!el2) throw new Error(`missing element #${id}`);
  return el2;
}
function el(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== void 0) node.textContent = text;
  return node;
}
function shortId(id) {
  return id.replace(/^(rev_|thr_|qi_|msg_)/, "").slice(0, 7);
}
function fmtTime(iso) {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  return d.toLocaleString();
}
function hexToRgba(hex, alpha) {
  const h = hex.replace("#", "");
  const r = parseInt(h.slice(0, 2), 16);
  const g = parseInt(h.slice(2, 4), 16);
  const b = parseInt(h.slice(4, 6), 16);
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}
function threadColor(threadId) {
  const idx = state.threads.findIndex((t) => t.id === threadId);
  if (idx >= 0) return COLORS[idx % COLORS.length];
  let h = 0;
  for (let i = 0; i < threadId.length; i++) h = h * 31 + threadId.charCodeAt(i) >>> 0;
  return COLORS[h % COLORS.length];
}
function toast(msg) {
  toastEl.textContent = msg;
  toastEl.hidden = false;
  if (state.toastTimer) window.clearTimeout(state.toastTimer);
  state.toastTimer = window.setTimeout(() => {
    toastEl.hidden = true;
  }, 4e3);
}
function errorMessage(e) {
  return e instanceof Error ? e.message : String(e);
}
async function boot() {
  article = $("document");
  docScroll = $("doc-scroll");
  popover = $("selection-popover");
  modal = $("modal");
  modalTitle = $("modal-title");
  modalBody = $("modal-body");
  highlightStyle = $("highlight-style");
  toastEl = $("toast");
  tooltip = $("highlight-tooltip");
  rail = $("rail");
  agentPanel = $("agent-panel");
  const resp = await fetch("/api/session", { credentials: "same-origin" });
  if (!resp.ok) throw new Error("could not load session");
  const payload = await resp.json();
  state = {
    api: new Api(payload.session.id),
    session: payload.session,
    doc: null,
    threads: [],
    revisions: [],
    activeThreadId: null,
    hoverThreadId: null,
    closedThreads: /* @__PURE__ */ new Set(),
    openedResolved: /* @__PURE__ */ new Set(),
    railCollapsed: false,
    theme: "light",
    reattachThreadId: null,
    lastSelection: null,
    selectedRevisionId: "",
    leafSpans: /* @__PURE__ */ new Map(),
    refreshTimer: null,
    toastTimer: null,
    agent: null,
    pendingAgentRefresh: false,
    agentFollowupTimer: null
  };
  applyTheme(document.documentElement.dataset.theme === "dark" ? "dark" : "light", false);
  setRailCollapsed(false);
  $("doc-path").textContent = state.session.documentPath;
  setupListeners();
  await refreshAll(true);
  await refreshAgent();
  connectEvents();
}
function connectEvents() {
  const es = new EventSource("/api/events", { withCredentials: true });
  es.onmessage = (ev) => {
    let data;
    try {
      data = JSON.parse(ev.data);
    } catch {
      return;
    }
    if (!data || data.type === "hello") return;
    if (data.sessionId && data.sessionId !== state.session.id) return;
    if (data.type === "agent") state.pendingAgentRefresh = true;
    scheduleRefresh();
  };
  es.onerror = () => {
    $("status-text").textContent = "Reconnecting to updates\u2026";
  };
  es.onopen = () => {
    $("status-text").textContent = "";
  };
}
function scheduleRefresh() {
  if (state.refreshTimer !== null) return;
  state.refreshTimer = window.setTimeout(async () => {
    state.refreshTimer = null;
    try {
      await refreshAll(false);
      if (state.pendingAgentRefresh) {
        state.pendingAgentRefresh = false;
        await refreshAgent();
      }
      $("status-text").textContent = "";
    } catch (e) {
      $("status-text").textContent = `Refresh failed: ${errorMessage(e)}`;
    }
  }, 30);
}
async function refreshAll(initial) {
  const [doc, threadsResp, revsResp] = await Promise.all([
    state.api.getDocument(),
    state.api.getThreads(),
    state.api.getRevisions()
  ]);
  const docChanged = !state.doc || state.doc.contentHash !== doc.contentHash;
  const prevLatest = state.revisions.length ? state.revisions[0].id : "";
  const prevStatus = new Map(state.threads.map((t) => [t.id, t.status]));
  const prevMessageCounts = new Map(state.threads.map((t) => [t.id, t.messages.length]));
  state.doc = doc;
  state.threads = threadsResp.threads;
  state.revisions = revsResp.revisions;
  for (const th of state.threads) {
    const prev = prevStatus.get(th.id);
    if (prev === "open" && th.status === "resolved") {
      state.openedResolved.delete(th.id);
      if (state.activeThreadId === th.id) state.activeThreadId = null;
    } else if (prev === "resolved" && th.status === "open") {
      state.closedThreads.delete(th.id);
      state.openedResolved.delete(th.id);
    }
    const prevCount = prevMessageCounts.get(th.id);
    if (prevCount !== void 0 && th.messages.length > prevCount) {
      state.closedThreads.delete(th.id);
    }
  }
  const newLatest = state.revisions.length ? state.revisions[0].id : "";
  if (!state.selectedRevisionId || !state.revisions.some((r) => r.id === state.selectedRevisionId)) {
    state.selectedRevisionId = newLatest;
  } else if (newLatest && newLatest !== prevLatest) {
    state.selectedRevisionId = newLatest;
  }
  if (docChanged || initial) {
    renderDocument();
  }
  renderOutline();
  renderRevisionControl();
  renderThreads();
  updateHighlights();
}
function renderDocument() {
  if (!state.doc) return;
  const prevTop = docScroll.scrollTop;
  const oldHash = article.dataset.hash;
  article.innerHTML = state.doc.html;
  article.dataset.hash = state.doc.contentHash;
  state.leafSpans = /* @__PURE__ */ new Map();
  article.querySelectorAll("[data-leaf]").forEach((sp) => {
    const id = sp.dataset.leaf;
    if (id) state.leafSpans.set(id, sp);
  });
  hideHighlightHover();
  tooltip.hidden = true;
  if (oldHash && oldHash !== state.doc.contentHash) {
    docScroll.scrollTop = prevTop;
    state.lastSelection = null;
  }
}
function renderOutline() {
  const list = $("outline-list");
  list.innerHTML = "";
  if (!state.doc) return;
  for (const h of state.doc.map.outline) {
    const btn = el("button", "outline-item", h.text || "(untitled)");
    btn.style.paddingLeft = `${10 + (Math.max(1, h.level) - 1) * 14}px`;
    btn.title = h.text;
    btn.addEventListener("click", () => {
      const target = document.getElementById(h.id);
      if (target) target.scrollIntoView({ behavior: "smooth", block: "start" });
    });
    list.appendChild(btn);
  }
}
function renderRevisionControl() {
  const sel = $("revision-select");
  sel.innerHTML = "";
  for (const rev of state.revisions) {
    const opt = document.createElement("option");
    opt.value = rev.id;
    const summary = rev.summary || (rev.source === "agent" ? "Agent edit" : rev.source === "external" ? "External edit" : "Revision");
    opt.textContent = `${shortId(rev.id)} \xB7 ${rev.source} \xB7 ${summary} \xB7 ${fmtTime(rev.createdAt)}`;
    sel.appendChild(opt);
  }
  if (state.selectedRevisionId) sel.value = state.selectedRevisionId;
  const restoreBtn = $("restore-btn");
  const updateRestoreState = () => {
    const latest = state.revisions.length ? state.revisions[0].id : "";
    const isCurrent = !state.selectedRevisionId || state.selectedRevisionId === latest;
    restoreBtn.disabled = isCurrent;
    restoreBtn.title = isCurrent ? "Already the current revision" : "Restore this revision as a new revision";
  };
  updateRestoreState();
  sel.onchange = () => {
    state.selectedRevisionId = sel.value;
    updateRestoreState();
  };
  $("view-diff-btn").onclick = () => {
    if (state.selectedRevisionId) void openDiff(state.selectedRevisionId);
  };
  restoreBtn.onclick = () => {
    if (state.selectedRevisionId) void restoreRevision(state.selectedRevisionId);
  };
}
async function openDiff(revId) {
  try {
    const detail = await state.api.getRevision(revId);
    modalTitle.textContent = `Revision ${shortId(detail.revision.id)} \xB7 ${detail.revision.source}${detail.revision.summary ? ` \xB7 ${detail.revision.summary}` : ""}`;
    modalBody.innerHTML = "";
    const meta = el("div", "msg-meta");
    meta.textContent = `Created ${fmtTime(detail.revision.createdAt)}` + (detail.parent ? ` \xB7 parent ${shortId(detail.parent.id)}` : " \xB7 initial");
    modalBody.appendChild(meta);
    const diff = el("div", "diff");
    for (const line of detail.diff) {
      const row = el("div", `diff-line ${line.kind}`, line.text);
      diff.appendChild(row);
    }
    modalBody.appendChild(diff);
    const actions = el("div", "modal-actions");
    const viewBtn = el("button", "btn", "View full content");
    viewBtn.onclick = () => {
      const pre = el("pre", "raw-revision", detail.content);
      pre.style.whiteSpace = "pre-wrap";
      modalBody.appendChild(pre);
      viewBtn.disabled = true;
    };
    const latest = state.revisions.length ? state.revisions[0].id : "";
    const isCurrent = detail.revision.id === latest;
    const restoreBtn = el("button", "btn primary", isCurrent ? "Current revision" : "Restore this revision");
    restoreBtn.disabled = isCurrent;
    restoreBtn.title = isCurrent ? "Already the current revision" : "Restore this revision as a new revision";
    restoreBtn.onclick = () => void restoreRevision(detail.revision.id);
    actions.appendChild(viewBtn);
    actions.appendChild(restoreBtn);
    modalBody.appendChild(actions);
    modal.hidden = false;
  } catch (e) {
    toast(`Could not load diff: ${errorMessage(e)}`);
  }
}
async function restoreRevision(revId, successMessage) {
  const latest = state.revisions.length ? state.revisions[0].id : "";
  if (!revId) {
    toast("Nothing to restore");
    return;
  }
  if (revId === latest) {
    toast("Already the current revision");
    return;
  }
  try {
    await state.api.restoreRevision(revId);
    modal.hidden = true;
    await refreshAll(false);
    toast(successMessage || `Restored revision ${shortId(revId)} as a new revision`);
  } catch (e) {
    toast(`Restore failed: ${errorMessage(e)}`);
  }
}
function closeModal() {
  modal.hidden = true;
}
function renderThreads() {
  const container = $("threads");
  container.innerHTML = "";
  $("thread-count").textContent = String(state.threads.length);
  $("rail-toggle-count").textContent = String(state.threads.length);
  if (state.threads.length === 0) {
    container.appendChild(el("div", "empty-rail", "Select text in the document to leave a comment. Highlights in the document open their comment thread."));
    return;
  }
  for (const th of state.threads) {
    container.appendChild(renderThreadCard(th));
  }
}
function updateThreadToggleButton(btn, closed) {
  const label = closed ? "Open comment" : "Close comment";
  btn.setAttribute("aria-expanded", String(!closed));
  btn.setAttribute("aria-label", label);
  btn.title = label;
  btn.innerHTML = "";
  const chevron = el("span", "thread-toggle-chevron", closed ? "\u25B8" : "\u25BE");
  chevron.setAttribute("aria-hidden", "true");
  btn.appendChild(chevron);
}
function isThreadClosed(th) {
  if (state.closedThreads.has(th.id)) return true;
  if (th.status === "resolved") {
    return !state.openedResolved.has(th.id) && state.activeThreadId !== th.id;
  }
  return false;
}
function applyThreadOpenState() {
  for (const th of state.threads) {
    const card = document.querySelector(`.thread-card[data-thread-id="${CSS.escape(th.id)}"]`);
    if (!card) continue;
    const closed = isThreadClosed(th);
    card.classList.toggle("closed", closed);
    const body = card.querySelector(".thread-body");
    if (body) body.hidden = closed;
    const btn = card.querySelector(".thread-toggle");
    if (btn) updateThreadToggleButton(btn, closed);
  }
}
function setThreadClosed(th, closed) {
  if (closed) {
    state.closedThreads.add(th.id);
    state.openedResolved.delete(th.id);
  } else {
    state.closedThreads.delete(th.id);
    if (th.status === "resolved") state.openedResolved.add(th.id);
  }
  applyThreadOpenState();
}
function renderThreadCard(th) {
  const card = el("div", "thread-card");
  card.dataset.threadId = th.id;
  card.style.setProperty("--thread-color", threadColor(th.id));
  if (state.activeThreadId === th.id) card.classList.add("active");
  if (th.status === "resolved") card.classList.add("resolved");
  const closed = isThreadClosed(th);
  if (closed) card.classList.add("closed");
  card.addEventListener("click", (ev) => {
    const target = ev.target;
    if (target.closest("button, textarea, input, select, a, .thread-actions, .attention-box, .reply-form")) return;
    setActiveThread(th.id);
  });
  const head = el("div", "thread-head");
  head.appendChild(el("span", "thread-dot"));
  const main = el("div", "thread-main");
  const quote = el("div", "thread-quote", th.anchor.quote || "(empty quote)");
  quote.title = th.anchor.quote;
  main.appendChild(quote);
  const metaRow = el("div", "thread-meta-row");
  if (th.anchor.unanchored) metaRow.appendChild(el("span", "badge unanchored", "Unanchored"));
  if (th.status === "resolved") metaRow.appendChild(el("span", "badge resolved", "Resolved"));
  const msgCount = th.messages.length;
  metaRow.appendChild(el("span", "thread-count-label", `${msgCount} message${msgCount === 1 ? "" : "s"}`));
  main.appendChild(metaRow);
  head.appendChild(main);
  const toggleBtn = el("button", "thread-toggle");
  toggleBtn.type = "button";
  updateThreadToggleButton(toggleBtn, closed);
  toggleBtn.onclick = (ev) => {
    ev.stopPropagation();
    setThreadClosed(th, !isThreadClosed(th));
  };
  head.appendChild(toggleBtn);
  card.appendChild(head);
  const body = el("div", "thread-body");
  body.hidden = closed;
  const actions = el("div", "thread-actions");
  const reattachBtn = el("button", "btn", "Reattach");
  reattachBtn.title = "Select text in the document, then attach it to this comment";
  reattachBtn.onclick = (ev) => {
    ev.stopPropagation();
    state.reattachThreadId = th.id;
    state.activeThreadId = th.id;
    popover.hidden = true;
    $("status-text").textContent = "Select text in the document to reattach this comment.";
    updateHighlights();
  };
  actions.appendChild(reattachBtn);
  const resolveBtn = el("button", "btn", th.status === "open" ? "Resolve" : "Reopen");
  resolveBtn.onclick = async (ev) => {
    ev.stopPropagation();
    const nextStatus = th.status === "open" ? "resolved" : "open";
    try {
      await state.api.setThreadStatus(th.id, nextStatus);
      if (nextStatus === "resolved") {
        state.openedResolved.delete(th.id);
        if (state.activeThreadId === th.id) state.activeThreadId = null;
      } else {
        state.closedThreads.delete(th.id);
        state.openedResolved.delete(th.id);
        state.activeThreadId = th.id;
      }
      await refreshAll(false);
    } catch (e) {
      toast(errorMessage(e));
    }
  };
  actions.appendChild(resolveBtn);
  body.appendChild(actions);
  const messages = el("div", "messages");
  const renderedQueue = /* @__PURE__ */ new Set();
  for (const msg of th.messages) {
    if (msg.author === "user") {
      const m = el("div", "msg user");
      const meta = el("div", "msg-meta", "You");
      m.appendChild(meta);
      m.appendChild(renderMessageBody(msg));
      messages.appendChild(m);
    } else {
      if (msg.body) {
        const m = el("div", "msg agent");
        m.appendChild(el("div", "msg-meta", "Agent"));
        m.appendChild(renderMessageBody(msg));
        messages.appendChild(m);
      }
    }
  }
  body.appendChild(messages);
  for (const item of th.queueItems) {
    if (item.state !== "done" || item.attention || item.error || item.resultRevisionId) {
      body.appendChild(renderQueueState(th, item));
    }
    if (item.resultRevisionId && !renderedQueue.has(item.resultRevisionId)) {
      renderedQueue.add(item.resultRevisionId);
      body.appendChild(renderEditCard(th, item, item.resultRevisionId));
    }
  }
  if (th.status === "open") {
    body.appendChild(renderReplyForm(th));
  }
  card.appendChild(body);
  return card;
}
function renderMessageBody(msg) {
  const body = el("div", "msg-body markdown-body");
  if (msg.html) {
    body.innerHTML = msg.html;
  } else {
    body.textContent = msg.body;
  }
  return body;
}
function stateLabel(s) {
  switch (s) {
    case "queued":
      return "Queued";
    case "resolving":
      return "Resolving\u2026";
    case "running":
      return "Working\u2026";
    case "needs_attention":
      return "Needs attention";
    case "failed":
      return "Failed";
    case "done":
      return "Done";
  }
}
function renderQueueState(th, item) {
  const box = el("div", "queue-box");
  const row = el("div", "queue-row");
  row.appendChild(el("span", `badge ${item.state}`, stateLabel(item.state)));
  if (item.comment && item.state !== "done") {
    const label = el("span", "msg-meta", `\u201C${item.comment}\u201D`);
    row.appendChild(label);
  }
  box.appendChild(row);
  if (item.state === "failed") {
    const att = el("div", "attention-box error");
    att.appendChild(el("div", "att-title", "Run failed"));
    att.appendChild(el("div", "", item.error || "Unknown error"));
    const btnRow = el("div", "btn-row");
    const retry = el("button", "btn", "Retry");
    retry.onclick = async (ev) => {
      ev.stopPropagation();
      try {
        await state.api.retryQueueItem(item.id);
        await refreshAll(false);
      } catch (e) {
        toast(errorMessage(e));
      }
    };
    btnRow.appendChild(retry);
    att.appendChild(btnRow);
    box.appendChild(att);
  }
  if (item.state === "needs_attention" && item.attention) {
    box.appendChild(renderAttention(th, item, item.attention));
  }
  return box;
}
function renderAttention(th, item, att) {
  if (att.kind === "permission") {
    const box2 = el("div", "attention-box");
    box2.appendChild(el("div", "att-title", "Permission needed"));
    const perms = att.permissions || [];
    for (const p of perms) {
      const line = el("div");
      line.appendChild(document.createTextNode(`${p.action}: `));
      line.appendChild(el("code", "", (p.resources || []).join(", ")));
      if (p.message) line.appendChild(document.createTextNode(` \u2014 ${p.message}`));
      box2.appendChild(line);
    }
    const row2 = el("div", "btn-row");
    const allow = el("button", "btn primary", "Allow once");
    allow.onclick = async (ev) => {
      ev.stopPropagation();
      try {
        await state.api.respondPermission(item.id, true);
        await refreshAll(false);
      } catch (e) {
        toast(errorMessage(e));
      }
    };
    const reject = el("button", "btn danger", "Reject");
    reject.onclick = async (ev) => {
      ev.stopPropagation();
      try {
        await state.api.respondPermission(item.id, false);
        await refreshAll(false);
      } catch (e) {
        toast(errorMessage(e));
      }
    };
    row2.appendChild(allow);
    row2.appendChild(reject);
    box2.appendChild(row2);
    return box2;
  }
  const box = el("div", "attention-box");
  box.appendChild(el("div", "att-title", "Anchor needs attention"));
  box.appendChild(el("div", "", att.message || "The highlighted text can no longer be identified."));
  const quote = el("div", "thread-quote", `Old highlight: \u201C${th.anchor.quote}\u201D`);
  box.appendChild(quote);
  const edit = el("textarea");
  edit.value = item.comment;
  edit.placeholder = "Edit the comment";
  box.appendChild(edit);
  const row = el("div", "btn-row");
  const save = el("button", "btn", "Save comment");
  save.onclick = async (ev) => {
    ev.stopPropagation();
    try {
      await state.api.editQueueComment(item.id, edit.value);
      await refreshAll(false);
      toast("Comment updated");
    } catch (e) {
      toast(errorMessage(e));
    }
  };
  const reattach = el("button", "btn", "Select text to reattach");
  reattach.onclick = (ev) => {
    ev.stopPropagation();
    state.reattachThreadId = th.id;
    state.activeThreadId = th.id;
    $("status-text").textContent = "Select text in the document to reattach this comment.";
    updateHighlights();
  };
  const retry = el("button", "btn primary", "Retry");
  retry.onclick = async (ev) => {
    ev.stopPropagation();
    try {
      await state.api.retryQueueItem(item.id);
      await refreshAll(false);
    } catch (e) {
      toast(errorMessage(e));
    }
  };
  row.appendChild(save);
  row.appendChild(reattach);
  row.appendChild(retry);
  box.appendChild(row);
  return box;
}
function renderEditCard(th, item, revId) {
  const rev = state.revisions.find((r) => r.id === revId);
  const card = el("div", "edit-card");
  const text = el("div");
  text.appendChild(el("strong", "", "Document edit: "));
  text.appendChild(document.createTextNode(rev?.summary || "Revised the document"));
  card.appendChild(text);
  const row = el("div", "btn-row");
  const view = el("button", "btn", "View diff");
  view.onclick = (ev) => {
    ev.stopPropagation();
    void openDiff(revId);
  };
  const baseRevId = item.baseRevisionId || rev?.parentId || "";
  const revert = el("button", "btn", "Revert");
  revert.disabled = !baseRevId;
  revert.title = baseRevId ? `Restore the document to before this change (revision ${shortId(baseRevId)})` : "No earlier revision to restore";
  revert.onclick = (ev) => {
    ev.stopPropagation();
    if (baseRevId) {
      void restoreRevision(baseRevId, `Reverted change; restored revision ${shortId(baseRevId)} as a new revision`);
    }
  };
  row.appendChild(view);
  row.appendChild(revert);
  card.appendChild(row);
  return card;
}
function renderReplyForm(th) {
  const form = el("div", "reply-form");
  const ta = el("textarea");
  ta.placeholder = "Reply to this comment\u2026";
  form.appendChild(ta);
  const row = el("div", "btn-row");
  const send = el("button", "btn primary", "Reply");
  let useSelection = false;
  const attach = el("label", "msg-meta");
  const cb = document.createElement("input");
  cb.type = "checkbox";
  attach.appendChild(cb);
  attach.appendChild(document.createTextNode(" attach selected passage"));
  if (!state.lastSelection) attach.style.display = "none";
  cb.onchange = () => {
    useSelection = cb.checked;
  };
  attach.onclick = (ev) => ev.stopPropagation();
  send.onclick = async (ev) => {
    ev.stopPropagation();
    const text = ta.value.trim();
    if (!text) return;
    const sel = useSelection && state.lastSelection ? state.lastSelection.selection : void 0;
    try {
      const updated = await state.api.reply(th.id, text, sel);
      await refreshAll(false);
      setActiveThread(updated.id);
    } catch (e) {
      toast(errorMessage(e));
    }
  };
  row.appendChild(send);
  row.appendChild(attach);
  form.appendChild(row);
  form.addEventListener("click", (ev) => ev.stopPropagation());
  return form;
}
function setActiveThread(id) {
  state.activeThreadId = id;
  document.querySelectorAll(".thread-card").forEach((card2) => {
    card2.classList.toggle("active", card2.dataset.threadId === id);
  });
  if (id) {
    state.closedThreads.delete(id);
    setRailCollapsed(false);
  }
  applyThreadOpenState();
  updateHighlights();
  if (!id) return;
  const card = document.querySelector(`.thread-card[data-thread-id="${CSS.escape(id)}"]`);
  if (card) card.scrollIntoView({ block: "nearest", behavior: "smooth" });
  const th = state.threads.find((t) => t.id === id);
  if (!th || !state.doc || th.anchor.unanchored) return;
  const ranges = sourceRangeToDomRanges(article, state.doc.map, th.anchor.start, th.anchor.end);
  if (ranges.length > 0) {
    const firstRange = ranges[0];
    const node = firstRange.startContainer.parentElement;
    if (node) node.scrollIntoView({ block: "center", behavior: "smooth" });
  }
}
function setRailCollapsed(collapsed) {
  state.railCollapsed = collapsed;
  rail.classList.toggle("collapsed", collapsed);
  const btn = $("rail-toggle");
  btn.classList.toggle("active", !collapsed);
  btn.setAttribute("aria-expanded", String(!collapsed));
}
var SUN_ICON = `<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="12" cy="12" r="4.2"/><path d="M12 2.5v2M12 19.5v2M4.6 4.6l1.4 1.4M18 18l1.4 1.4M2.5 12h2M19.5 12h2M4.6 19.4 6 18M18 6l1.4-1.4"/></svg>`;
var MOON_ICON = `<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linejoin="round"><path d="M20 14.5A8.5 8.5 0 0 1 9.5 4 8.5 8.5 0 1 0 20 14.5Z"/></svg>`;
function applyTheme(theme, persist = true) {
  state.theme = theme;
  document.documentElement.dataset.theme = theme;
  const favicon = document.getElementById("app-favicon");
  if (favicon) favicon.setAttribute("href", `/static/trees-favicon-${theme}.svg`);
  const btn = $("theme-toggle");
  btn.innerHTML = theme === "dark" ? SUN_ICON : MOON_ICON;
  const label = theme === "dark" ? "Switch to light theme" : "Switch to dark theme";
  btn.title = label;
  btn.setAttribute("aria-label", label);
  if (persist) {
    try {
      localStorage.setItem("trees-theme", theme);
    } catch {
    }
  }
}
function updateHighlights() {
  const anyWindow = window;
  const cssHighlights = anyWindow.CSS?.highlights;
  const HighlightCtor = anyWindow.Highlight;
  highlightStyle.textContent = "";
  if (!cssHighlights || !HighlightCtor || !state.doc) return;
  for (const name of Array.from(cssHighlights.keys())) {
    if (String(name).startsWith("trees-")) cssHighlights.delete(name);
  }
  const dark = state.theme === "dark";
  for (const th of state.threads) {
    if (th.status === "resolved" || th.anchor.unanchored) continue;
    const ranges = sourceRangeToDomRanges(article, state.doc.map, th.anchor.start, th.anchor.end);
    if (ranges.length === 0) continue;
    const color = threadColor(th.id);
    const active = th.id === state.activeThreadId;
    const hover = th.id === state.hoverThreadId;
    const name = `trees-${th.id.replace(/[^a-zA-Z0-9_-]/g, "_")}`;
    cssHighlights.set(name, new HighlightCtor(...ranges));
    const fillAlpha = active ? dark ? 0.46 : 0.34 : hover ? dark ? 0.38 : 0.28 : dark ? 0.24 : 0.17;
    const lineAlpha = active ? 0.95 : hover ? 0.85 : dark ? 0.75 : 0.6;
    const thick = active ? 3 : hover ? 2.5 : 2;
    highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(color, fillAlpha)}; text-decoration-line: underline; text-decoration-style: solid; text-decoration-color: ${hexToRgba(color, lineAlpha)}; text-decoration-thickness: ${thick}px; text-decoration-skip-ink: none; }
`;
  }
}
function rangeAtPoint(x, y) {
  const anyDoc = document;
  if (typeof anyDoc.caretRangeFromPoint === "function") {
    return anyDoc.caretRangeFromPoint(x, y);
  }
  if (typeof anyDoc.caretPositionFromPoint === "function") {
    const pos = anyDoc.caretPositionFromPoint(x, y);
    if (!pos) return null;
    const range = document.createRange();
    range.setStart(pos.offsetNode, pos.offset);
    range.collapse(true);
    return range;
  }
  return null;
}
function threadAtPoint(x, y) {
  if (!state.doc) return null;
  const under = document.elementFromPoint(x, y);
  if (!under || !article.contains(under) || !under.closest("[data-leaf]")) return null;
  const range = rangeAtPoint(x, y);
  if (!range || !article.contains(range.startContainer)) return null;
  const src = pointToSource(article, state.doc.map, range.startContainer, range.startOffset);
  if (src === null) return null;
  return state.threads.find((t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end) || null;
}
function hideHighlightHover() {
  if (state.hoverThreadId !== null) {
    state.hoverThreadId = null;
    updateHighlights();
  }
  article.classList.remove("over-highlight");
  tooltip.hidden = true;
}
function renderHighlightTooltip(th) {
  tooltip.innerHTML = "";
  const head = el("div", "hl-tip-head");
  const dot = el("span", "hl-tip-dot");
  dot.style.background = threadColor(th.id);
  head.appendChild(dot);
  head.appendChild(el("span", "", th.status === "resolved" ? "Resolved comment" : "Comment"));
  head.appendChild(el("span", "hl-tip-hint", isThreadClosed(th) ? "Click to open" : "Click to focus"));
  tooltip.appendChild(head);
  tooltip.appendChild(el("div", "hl-tip-quote", th.anchor.quote || "Highlighted passage"));
  const last = th.messages[th.messages.length - 1];
  const preview = last && last.body || "";
  if (preview) {
    const clean = preview.replace(/[#*`>_~[\]()]/g, " ").replace(/\s+/g, " ").trim().slice(0, 150);
    if (clean) tooltip.appendChild(el("div", "hl-tip-body", clean));
  }
}
function handleArticleMouseMove(ev) {
  if (!state.doc) return;
  const sel = window.getSelection();
  if (sel && !sel.isCollapsed) {
    hideHighlightHover();
    return;
  }
  const hit = threadAtPoint(ev.clientX, ev.clientY);
  const hitId = hit ? hit.id : null;
  if (hitId !== state.hoverThreadId) {
    state.hoverThreadId = hitId;
    updateHighlights();
  }
  article.classList.toggle("over-highlight", !!hit);
  if (!hit) {
    tooltip.hidden = true;
    return;
  }
  renderHighlightTooltip(hit);
  tooltip.hidden = false;
  const rect = tooltip.getBoundingClientRect();
  let left = ev.clientX + 14;
  let top = ev.clientY + 16;
  if (left + rect.width > window.innerWidth - 8) left = Math.max(8, ev.clientX - rect.width - 14);
  if (top + rect.height > window.innerHeight - 8) top = Math.max(8, ev.clientY - rect.height - 16);
  tooltip.style.left = `${left}px`;
  tooltip.style.top = `${top}px`;
}
function hidePopover() {
  popover.hidden = true;
  popover.innerHTML = "";
}
function handleSelection() {
  if (!state.doc) return;
  const sel = window.getSelection();
  if (!sel || sel.rangeCount === 0 || sel.isCollapsed || !sel.anchorNode || !article.contains(sel.anchorNode)) {
    hidePopover();
    return;
  }
  hideHighlightHover();
  const range = sel.getRangeAt(0);
  const resolved = selectionToSource(article, state.doc.map, range);
  if (!resolved) {
    hidePopover();
    return;
  }
  const text = sel.toString();
  state.lastSelection = { selection: resolved, text };
  showPopover(resolved, range.getBoundingClientRect());
}
function showPopover(sel, rect) {
  popover.innerHTML = "";
  popover.hidden = false;
  if (state.reattachThreadId) {
    const thId = state.reattachThreadId;
    const th = state.threads.find((t) => t.id === thId);
    const btn = el("button", "btn primary", `Reattach to \u201C${(th?.anchor.quote || "comment").slice(0, 40)}\u201D`);
    btn.onclick = async (ev) => {
      ev.stopPropagation();
      try {
        await state.api.reanchor(thId, sel.start, sel.end);
        state.reattachThreadId = null;
        state.lastSelection = null;
        hidePopover();
        window.getSelection()?.removeAllRanges();
        await refreshAll(false);
        toast("Highlight reattached");
      } catch (e) {
        toast(errorMessage(e));
      }
    };
    const cancel = el("button", "btn", "Cancel");
    cancel.onclick = () => {
      state.reattachThreadId = null;
      hidePopover();
    };
    popover.appendChild(btn);
    popover.appendChild(document.createTextNode(" "));
    popover.appendChild(cancel);
  } else {
    const commentBtn = el("button", "btn primary", "Comment");
    commentBtn.onclick = (ev) => {
      ev.stopPropagation();
      const form = el("div", "pop-form");
      const ta = document.createElement("textarea");
      ta.placeholder = "Leave a comment\u2026";
      const row = el("div", "btn-row");
      const submit = el("button", "btn primary", "Comment");
      const cancel = el("button", "btn", "Cancel");
      submit.onclick = async (e) => {
        e.stopPropagation();
        const text = ta.value.trim();
        if (!text) return;
        try {
          const th = await state.api.createComment(sel.start, sel.end, text);
          hidePopover();
          state.lastSelection = null;
          window.getSelection()?.removeAllRanges();
          await refreshAll(false);
          setActiveThread(th.id);
        } catch (err) {
          toast(errorMessage(err));
        }
      };
      cancel.onclick = (e) => {
        e.stopPropagation();
        hidePopover();
      };
      row.appendChild(submit);
      row.appendChild(cancel);
      form.appendChild(ta);
      form.appendChild(row);
      popover.innerHTML = "";
      popover.appendChild(form);
      ta.focus();
    };
    popover.appendChild(commentBtn);
  }
  const vw = window.innerWidth;
  const vh = window.innerHeight;
  const popRect = popover.getBoundingClientRect();
  let left = rect.left + rect.width / 2 - popRect.width / 2;
  let top = rect.bottom + 8;
  if (top + popRect.height > vh - 8) top = Math.max(8, rect.top - popRect.height - 8);
  left = Math.max(8, Math.min(left, vw - popRect.width - 8));
  popover.style.left = `${left}px`;
  popover.style.top = `${top}px`;
}
function fmtTokens(n) {
  if (!isFinite(n) || n <= 0) return "0";
  if (n >= 1e6) return `${(n / 1e6).toFixed(2).replace(/\.?0+$/, "")}M`;
  if (n >= 1e3) return `${(n / 1e3).toFixed(1).replace(/\.0$/, "")}k`;
  return String(Math.round(n));
}
function modelKey(providerId, modelId) {
  return JSON.stringify([providerId, modelId]);
}
function parseModelKey(value) {
  try {
    const parsed = JSON.parse(value);
    if (Array.isArray(parsed) && parsed.length === 2 && typeof parsed[0] === "string" && typeof parsed[1] === "string") {
      return [parsed[0], parsed[1]];
    }
  } catch {
  }
  return null;
}
function findAgentModel(agent, sel) {
  if (!agent || !sel) return void 0;
  return agent.models.find((m) => m.providerId === sel.providerId && m.modelId === sel.modelId);
}
function agentModelName(agent) {
  const sel = agent?.current;
  if (!sel) return "Agent";
  const opt = findAgentModel(agent, sel);
  return opt?.name || sel.modelId || "Agent";
}
function variantLabel(v) {
  if (!v) return "Default";
  return v.charAt(0).toUpperCase() + v.slice(1);
}
function contextPercent(ctx) {
  if (!ctx || !ctx.available || !ctx.max || ctx.max <= 0) return null;
  return Math.max(0, Math.min(100, Math.round(ctx.used / ctx.max * 100)));
}
function isContextWarning(ctx) {
  if (!ctx || !ctx.available || !ctx.max || ctx.max <= 0) return false;
  if (ctx.used / ctx.max >= 0.8) return true;
  return !!ctx.compactionTrigger && ctx.used >= ctx.compactionTrigger;
}
function isContextDanger(ctx) {
  return !!ctx && ctx.available && ctx.max > 0 && ctx.used / ctx.max >= 0.95;
}
async function refreshAgent() {
  try {
    state.agent = await state.api.getAgent();
    renderAgent();
  } catch (e) {
    if (!state.agent) {
      state.agent = {
        available: false,
        busy: false,
        pending: 0,
        compacting: false,
        canCompact: false,
        compactReason: "Agent state unavailable",
        models: [],
        error: errorMessage(e)
      };
    }
    renderAgent();
  }
  scheduleAgentFollowup();
}
function scheduleAgentFollowup() {
  if (state.agentFollowupTimer !== null) {
    window.clearTimeout(state.agentFollowupTimer);
    state.agentFollowupTimer = null;
  }
  const agent = state.agent;
  if (!agent || !agent.compacting && !agent.busy) return;
  state.agentFollowupTimer = window.setTimeout(async () => {
    state.agentFollowupTimer = null;
    await refreshAgent();
  }, 1200);
}
function renderAgent() {
  const btn = $("agent-btn");
  const modelEl = $("agent-chip-model");
  const effortEl = $("agent-chip-effort");
  const fill = $("agent-chip-fill");
  const pctEl = $("agent-chip-pct");
  const agent = state.agent;
  btn.classList.remove("unavailable", "warning", "danger", "compacting", "active");
  btn.classList.toggle("active", !agentPanel.hidden);
  if (!agent) {
    modelEl.textContent = "Agent";
    effortEl.hidden = true;
    fill.style.width = "0%";
    pctEl.textContent = "";
    btn.title = "Agent model and context";
    if (!agentPanel.hidden) renderAgentPanel();
    return;
  }
  if (!agent.available) {
    modelEl.textContent = "Agent off";
    effortEl.hidden = true;
    fill.style.width = "0%";
    pctEl.textContent = "";
    btn.classList.add("unavailable");
    btn.title = agent.compactReason || "Agent is not configured";
    if (!agentPanel.hidden) renderAgentPanel();
    return;
  }
  modelEl.textContent = agentModelName(agent);
  const opt = findAgentModel(agent, agent.current);
  const variants = opt?.variants || [];
  const effort = agent.current?.variant || "";
  if (effort) {
    effortEl.hidden = false;
    effortEl.textContent = effort;
  } else if (variants.length > 0) {
    effortEl.hidden = false;
    effortEl.textContent = "default";
  } else {
    effortEl.hidden = true;
    effortEl.textContent = "";
  }
  const pct = contextPercent(agent.context);
  if (pct === null) {
    fill.style.width = "0%";
    pctEl.textContent = agent.context && agent.context.max > 0 ? "\u2014" : "";
  } else {
    fill.style.width = `${pct}%`;
    pctEl.textContent = `${pct}%`;
  }
  if (isContextDanger(agent.context)) btn.classList.add("danger");
  else if (isContextWarning(agent.context)) btn.classList.add("warning");
  if (agent.compacting) btn.classList.add("compacting");
  const ctx = agent.context;
  const contextTitle = ctx && ctx.max > 0 ? ctx.available ? `${ctx.used.toLocaleString()} / ${ctx.max.toLocaleString()} tokens (${pct ?? 0}%)` : `${ctx.max.toLocaleString()} token context; usage unavailable` : "No context data";
  btn.title = `${agentModelName(agent)}${effort ? ` \xB7 ${effort}` : ""} \xB7 ${contextTitle}`;
  if (!agentPanel.hidden) renderAgentPanel();
}
function renderAgentPanel() {
  if (agentPanel.hidden) return;
  const agent = state.agent;
  agentPanel.innerHTML = "";
  const header = el("div", "agent-panel-header");
  header.appendChild(el("span", "agent-panel-title", "Agent context"));
  const close = el("button", "icon-btn small", "\u2715");
  close.type = "button";
  close.title = "Close";
  close.setAttribute("aria-label", "Close agent context");
  close.onclick = () => setAgentPanelOpen(false);
  header.appendChild(close);
  agentPanel.appendChild(header);
  if (!agent) {
    agentPanel.appendChild(el("div", "agent-panel-note", "Loading agent state\u2026"));
    positionAgentPanel();
    return;
  }
  if (!agent.available) {
    agentPanel.appendChild(el("div", "agent-panel-note", agent.compactReason || "Agent is not configured for this review session."));
    positionAgentPanel();
    return;
  }
  if (agent.error) {
    agentPanel.appendChild(el("div", "agent-panel-error", `Agent error: ${agent.error}`));
  }
  const form = el("div", "agent-form");
  const current = agent.current;
  const modelField = el("label", "agent-field");
  modelField.appendChild(el("span", "agent-field-label", "Model"));
  const modelSel = document.createElement("select");
  modelSel.id = "agent-model-select";
  modelSel.setAttribute("aria-label", "Agent model");
  const curKey = current ? modelKey(current.providerId, current.modelId) : "";
  const currentOpt = findAgentModel(agent, current);
  if (agent.models.length === 0) {
    const opt = document.createElement("option");
    opt.value = "";
    opt.textContent = "No models available";
    modelSel.appendChild(opt);
  } else {
    if (curKey && !currentOpt) {
      const opt = document.createElement("option");
      opt.value = curKey;
      opt.textContent = current ? `${current.modelId} (current)` : "Current model";
      modelSel.appendChild(opt);
    }
    const groups = /* @__PURE__ */ new Map();
    for (const m of agent.models) {
      let group = groups.get(m.providerId);
      if (!group) {
        group = document.createElement("optgroup");
        group.label = m.providerId;
        groups.set(m.providerId, group);
        modelSel.appendChild(group);
      }
      const opt = document.createElement("option");
      opt.value = modelKey(m.providerId, m.modelId);
      opt.textContent = m.name || m.modelId;
      if (m.contextLimit > 0) opt.title = `${fmtTokens(m.contextLimit)} token context`;
      group.appendChild(opt);
    }
    if (curKey) modelSel.value = curKey;
  }
  modelSel.disabled = agentControlBusy || agent.compacting || agent.models.length === 0;
  modelSel.onchange = () => {
    const parsed = parseModelKey(modelSel.value);
    if (!parsed) return;
    void changeAgentModel({ providerId: parsed[0], modelId: parsed[1], variant: "" });
  };
  modelField.appendChild(modelSel);
  form.appendChild(modelField);
  const effortField = el("label", "agent-field");
  effortField.appendChild(el("span", "agent-field-label", "Effort"));
  const effortSel = document.createElement("select");
  effortSel.id = "agent-effort-select";
  effortSel.setAttribute("aria-label", "Agent effort");
  const variants = currentOpt?.variants || [];
  if (variants.length === 0) {
    const opt = document.createElement("option");
    opt.value = "";
    opt.textContent = "Not supported by this model";
    effortSel.appendChild(opt);
    effortSel.disabled = true;
  } else {
    const def = document.createElement("option");
    def.value = "";
    def.textContent = "Default";
    effortSel.appendChild(def);
    for (const v of variants) {
      const opt = document.createElement("option");
      opt.value = v;
      opt.textContent = variantLabel(v);
      effortSel.appendChild(opt);
    }
    effortSel.value = current?.variant && variants.includes(current.variant) ? current.variant : "";
    effortSel.disabled = agentControlBusy || agent.compacting;
    effortSel.onchange = () => {
      if (!current) return;
      void changeAgentModel({ providerId: current.providerId, modelId: current.modelId, variant: effortSel.value });
    };
  }
  effortField.appendChild(effortSel);
  form.appendChild(effortField);
  agentPanel.appendChild(form);
  const ctxBox = el("div", "agent-context");
  const row = el("div", "agent-context-row");
  row.appendChild(el("span", "agent-field-label", "Context"));
  const value = el("span", "agent-context-value");
  value.id = "agent-context-value";
  const ctx = agent.context;
  const pct = contextPercent(ctx);
  if (ctx && ctx.max > 0) {
    if (ctx.available) {
      value.textContent = `${fmtTokens(ctx.used)} / ${fmtTokens(ctx.max)}${pct !== null ? ` (${pct}%)` : ""}`;
      value.title = `${ctx.used.toLocaleString()} / ${ctx.max.toLocaleString()} tokens`;
    } else {
      value.textContent = `\u2014 / ${fmtTokens(ctx.max)}`;
      value.title = "Context usage unavailable";
    }
  } else {
    value.textContent = "No context data";
  }
  row.appendChild(value);
  ctxBox.appendChild(row);
  const bar = el("div", "agent-progress");
  const barFill = el("div", "agent-progress-fill");
  barFill.id = "agent-context-bar";
  barFill.style.width = `${pct ?? 0}%`;
  if (isContextDanger(ctx)) barFill.classList.add("danger");
  else if (isContextWarning(ctx)) barFill.classList.add("warning");
  bar.appendChild(barFill);
  ctxBox.appendChild(bar);
  const metaParts = [];
  if (ctx?.available) {
    if (ctx.compactionTrigger) metaParts.push(`Compaction at ${fmtTokens(ctx.compactionTrigger)}`);
    if (ctx.compactionCount > 0) metaParts.push(`${ctx.compactionCount} compaction${ctx.compactionCount === 1 ? "" : "s"}`);
  } else if (ctx && ctx.max > 0) {
    metaParts.push("Usage unavailable");
  }
  if (agent.compacting) metaParts.push("Compacting\u2026");
  if (metaParts.length > 0) {
    const meta = el("div", "agent-context-meta", metaParts.join(" \xB7 "));
    meta.id = "agent-context-meta";
    ctxBox.appendChild(meta);
  }
  agentPanel.appendChild(ctxBox);
  if (agent.compactionError) {
    agentPanel.appendChild(el("div", "agent-panel-error", `Compaction failed: ${agent.compactionError}`));
  }
  const actions = el("div", "agent-actions");
  const compactBtn = el("button", "btn primary");
  compactBtn.type = "button";
  compactBtn.id = "agent-compact-btn";
  compactBtn.textContent = agent.compacting ? "Compacting\u2026" : "Compact session";
  compactBtn.disabled = !agent.canCompact || agentControlBusy;
  compactBtn.title = agent.compactReason || "Summarize the conversation to free context";
  compactBtn.onclick = (ev) => {
    ev.stopPropagation();
    void compactSessionAction();
  };
  actions.appendChild(compactBtn);
  agentPanel.appendChild(actions);
  agentPanel.appendChild(
    el(
      "div",
      "agent-hint",
      "Summarizes the conversation to free context. Replying in an older comment thread automatically re-sends that thread's history."
    )
  );
  positionAgentPanel();
}
function positionAgentPanel() {
  if (agentPanel.hidden) return;
  const btnRect = $("agent-btn").getBoundingClientRect();
  const panelRect = agentPanel.getBoundingClientRect();
  let left = btnRect.right - panelRect.width;
  left = Math.max(8, Math.min(left, window.innerWidth - panelRect.width - 8));
  let top = btnRect.bottom + 8;
  if (top + panelRect.height > window.innerHeight - 8) {
    top = Math.max(8, btnRect.top - panelRect.height - 8);
  }
  agentPanel.style.left = `${left}px`;
  agentPanel.style.top = `${top}px`;
}
function setAgentPanelOpen(open) {
  agentPanel.hidden = !open;
  const btn = $("agent-btn");
  btn.setAttribute("aria-expanded", String(open));
  btn.classList.toggle("active", open);
  if (open) {
    renderAgentPanel();
    positionAgentPanel();
  }
}
async function changeAgentModel(sel) {
  if (agentControlBusy) return;
  agentControlBusy = true;
  renderAgent();
  try {
    const view = await state.api.setAgentModel(sel);
    state.agent = view;
    const name = agentModelName(view);
    toast(`Agent model set to ${name}${view.current?.variant ? ` \xB7 ${view.current.variant}` : ""}`);
  } catch (e) {
    toast(`Could not change model: ${errorMessage(e)}`);
    try {
      state.agent = await state.api.getAgent();
    } catch {
    }
  } finally {
    agentControlBusy = false;
    renderAgent();
    scheduleAgentFollowup();
  }
}
async function compactSessionAction() {
  const agent = state.agent;
  if (!agent || !agent.canCompact || agentControlBusy) return;
  agentControlBusy = true;
  renderAgent();
  try {
    const view = await state.api.compactSession();
    state.agent = view;
    toast("Compacting session\u2026");
  } catch (e) {
    toast(`Compaction failed: ${errorMessage(e)}`);
    try {
      state.agent = await state.api.getAgent();
    } catch {
    }
  } finally {
    agentControlBusy = false;
    renderAgent();
    scheduleAgentFollowup();
  }
}
function setupListeners() {
  $("outline-toggle").onclick = () => {
    $("outline").classList.toggle("collapsed");
  };
  $("theme-toggle").onclick = () => applyTheme(state.theme === "dark" ? "light" : "dark");
  $("agent-btn").onclick = (ev) => {
    ev.stopPropagation();
    setAgentPanelOpen(agentPanel.hidden);
  };
  window.addEventListener("resize", () => {
    if (!agentPanel.hidden) positionAgentPanel();
  });
  $("rail-toggle").onclick = () => setRailCollapsed(!state.railCollapsed);
  $("rail-close").onclick = () => setRailCollapsed(true);
  $("modal-close").onclick = () => closeModal();
  modal.addEventListener("click", (ev) => {
    if (ev.target === modal) closeModal();
  });
  document.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      if (!modal.hidden) closeModal();
      else if (!popover.hidden) hidePopover();
      else if (!agentPanel.hidden) setAgentPanelOpen(false);
    }
  });
  article.addEventListener("mouseup", () => window.setTimeout(handleSelection, 0));
  article.addEventListener("keyup", () => window.setTimeout(handleSelection, 0));
  article.addEventListener("mousemove", handleArticleMouseMove);
  article.addEventListener("mouseleave", hideHighlightHover);
  docScroll.addEventListener("scroll", () => {
    if (!tooltip.hidden || state.hoverThreadId !== null) hideHighlightHover();
  });
  article.addEventListener("click", (ev) => {
    const sel = window.getSelection();
    if (sel && !sel.isCollapsed) return;
    if (!state.doc) return;
    const range = rangeAtPoint(ev.clientX, ev.clientY);
    if (!range) return;
    const src = pointToSource(article, state.doc.map, range.startContainer, range.startOffset);
    if (src === null) return;
    const hit = state.threads.find(
      (t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end
    );
    setActiveThread(hit ? hit.id : null);
  });
  document.addEventListener("mousedown", (ev) => {
    const target = ev.target;
    if (!popover.hidden && !popover.contains(target) && !article.contains(target)) {
      hidePopover();
    }
    if (!agentPanel.hidden && !agentPanel.contains(target) && !$("agent-btn").contains(target)) {
      setAgentPanelOpen(false);
    }
  });
}
boot().catch((e) => {
  document.body.innerHTML = `<pre style="padding:20px;color:#b91c1c">Failed to start trees UI: ${String(e)}</pre>`;
});
