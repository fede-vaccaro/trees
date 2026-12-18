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
var COLORS = ["#f59e0b", "#3b82f6", "#10b981", "#ef4444", "#8b5cf6", "#ec4899", "#14b8a6", "#f97316"];
var state;
var article;
var docScroll;
var popover;
var modal;
var modalTitle;
var modalBody;
var highlightStyle;
var toastEl;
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
    reattachThreadId: null,
    lastSelection: null,
    selectedRevisionId: "",
    leafSpans: /* @__PURE__ */ new Map(),
    refreshTimer: null,
    toastTimer: null
  };
  $("doc-path").textContent = state.session.documentPath;
  setupListeners();
  await refreshAll(true);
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
  state.doc = doc;
  state.threads = threadsResp.threads;
  state.revisions = revsResp.revisions;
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
  sel.onchange = () => {
    state.selectedRevisionId = sel.value;
  };
  $("view-diff-btn").onclick = () => {
    if (state.selectedRevisionId) void openDiff(state.selectedRevisionId);
  };
  $("restore-btn").onclick = () => {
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
    const restoreBtn = el("button", "btn primary", "Restore this revision");
    restoreBtn.onclick = () => void restoreRevision(detail.revision.id);
    actions.appendChild(viewBtn);
    actions.appendChild(restoreBtn);
    modalBody.appendChild(actions);
    modal.hidden = false;
  } catch (e) {
    toast(`Could not load diff: ${errorMessage(e)}`);
  }
}
async function restoreRevision(revId) {
  try {
    await state.api.restoreRevision(revId);
    modal.hidden = true;
    await refreshAll(false);
    toast(`Restored revision ${shortId(revId)} as a new revision`);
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
  if (state.threads.length === 0) {
    container.appendChild(el("div", "empty-rail", "Select text in the document to leave a comment."));
    return;
  }
  for (const th of state.threads) {
    container.appendChild(renderThreadCard(th));
  }
}
function renderThreadCard(th) {
  const card = el("div", "thread-card");
  card.dataset.threadId = th.id;
  card.style.setProperty("--thread-color", threadColor(th.id));
  if (state.activeThreadId === th.id) card.classList.add("active");
  if (th.status === "resolved") card.classList.add("resolved");
  card.addEventListener("click", (ev) => {
    const target = ev.target;
    if (target.closest("button, textarea, input, select, a, .thread-actions, .attention-box, .reply-form")) return;
    setActiveThread(th.id);
  });
  const head = el("div", "thread-head");
  const quote = el("div", "thread-quote", th.anchor.quote || "(empty quote)");
  quote.title = th.anchor.quote;
  head.appendChild(quote);
  const actions = el("div", "thread-actions");
  if (th.anchor.unanchored) {
    actions.appendChild(el("span", "badge unanchored", "Unanchored"));
  }
  if (th.status === "resolved") {
    actions.appendChild(el("span", "badge resolved", "Resolved"));
  }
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
    try {
      await state.api.setThreadStatus(th.id, th.status === "open" ? "resolved" : "open");
      await refreshAll(false);
    } catch (e) {
      toast(errorMessage(e));
    }
  };
  actions.appendChild(resolveBtn);
  head.appendChild(actions);
  card.appendChild(head);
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
  card.appendChild(messages);
  for (const item of th.queueItems) {
    if (item.state !== "done" || item.attention || item.error || item.resultRevisionId) {
      card.appendChild(renderQueueState(th, item));
    }
    if (item.resultRevisionId && !renderedQueue.has(item.resultRevisionId)) {
      renderedQueue.add(item.resultRevisionId);
      card.appendChild(renderEditCard(th, item, item.resultRevisionId));
    }
  }
  if (th.status === "open") {
    card.appendChild(renderReplyForm(th));
  }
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
  const restore = el("button", "btn", "Restore");
  restore.onclick = (ev) => {
    ev.stopPropagation();
    void restoreRevision(revId);
  };
  row.appendChild(view);
  row.appendChild(restore);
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
function updateHighlights() {
  const anyWindow = window;
  const cssHighlights = anyWindow.CSS?.highlights;
  const HighlightCtor = anyWindow.Highlight;
  highlightStyle.textContent = "";
  if (!cssHighlights || !HighlightCtor || !state.doc) return;
  for (const name of Array.from(cssHighlights.keys())) {
    if (String(name).startsWith("mdreview-")) cssHighlights.delete(name);
  }
  for (const th of state.threads) {
    if (th.status === "resolved" || th.anchor.unanchored) continue;
    const ranges = sourceRangeToDomRanges(article, state.doc.map, th.anchor.start, th.anchor.end);
    if (ranges.length === 0) continue;
    const color = threadColor(th.id);
    const active = th.id === state.activeThreadId;
    const name = `mdreview-${th.id.replace(/[^a-zA-Z0-9_-]/g, "_")}`;
    cssHighlights.set(name, new HighlightCtor(...ranges));
    highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(color, active ? 0.42 : 0.22)}; }
`;
  }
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
function setupListeners() {
  $("outline-toggle").onclick = () => {
    $("outline").classList.toggle("collapsed");
  };
  $("modal-close").onclick = () => closeModal();
  modal.addEventListener("click", (ev) => {
    if (ev.target === modal) closeModal();
  });
  document.addEventListener("keydown", (ev) => {
    if (ev.key === "Escape") {
      if (!modal.hidden) closeModal();
      else if (!popover.hidden) hidePopover();
    }
  });
  article.addEventListener("mouseup", () => window.setTimeout(handleSelection, 0));
  article.addEventListener("keyup", () => window.setTimeout(handleSelection, 0));
  article.addEventListener("click", (ev) => {
    const sel = window.getSelection();
    if (sel && !sel.isCollapsed) return;
    if (!state.doc) return;
    const anyDoc = document;
    let range = null;
    if (typeof anyDoc.caretRangeFromPoint === "function") {
      range = anyDoc.caretRangeFromPoint(ev.clientX, ev.clientY);
    }
    if (!range) return;
    const src = pointToSource(article, state.doc.map, range.startContainer, range.startOffset);
    if (src === null) return;
    const hit = state.threads.find(
      (t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end
    );
    setActiveThread(hit ? hit.id : null);
  });
  document.addEventListener("mousedown", (ev) => {
    if (popover.hidden) return;
    if (popover.contains(ev.target)) return;
    if (article.contains(ev.target)) return;
    hidePopover();
  });
}
boot().catch((e) => {
  document.body.innerHTML = `<pre style="padding:20px;color:#b91c1c">Failed to start mdreview UI: ${String(e)}</pre>`;
});
