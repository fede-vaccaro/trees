import {
  Api,
  type Attention,
  type DocumentView,
  type Message,
  type QueueItem,
  type Revision,
  type RevisionDetail,
  type Session,
  type ThreadView,
} from "./api";
import {
  pointToSource,
  selectionToSource,
  sourceRangeToDomRanges,
  type ResolvedSelection,
} from "./sourceMap";

interface PopoverState {
  selection: ResolvedSelection;
  text: string;
}

interface State {
  api: Api;
  session: Session;
  doc: DocumentView | null;
  threads: ThreadView[];
  revisions: Revision[];
  activeThreadId: string | null;
  reattachThreadId: string | null;
  lastSelection: PopoverState | null;
  selectedRevisionId: string;
  leafSpans: Map<string, HTMLElement>;
  refreshTimer: number | null;
  toastTimer: number | null;
}

const COLORS = ["#f59e0b", "#3b82f6", "#10b981", "#ef4444", "#8b5cf6", "#ec4899", "#14b8a6", "#f97316"];

let state: State;
let article: HTMLElement;
let docScroll: HTMLElement;
let popover: HTMLElement;
let modal: HTMLElement;
let modalTitle: HTMLElement;
let modalBody: HTMLElement;
let highlightStyle: HTMLStyleElement;
let toastEl: HTMLElement;

function $(id: string): HTMLElement {
  const el = document.getElementById(id);
  if (!el) throw new Error(`missing element #${id}`);
  return el;
}

function el<K extends keyof HTMLElementTagNameMap>(
  tag: K,
  className?: string,
  text?: string,
): HTMLElementTagNameMap[K] {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text !== undefined) node.textContent = text;
  return node;
}

function shortId(id: string): string {
  return id.replace(/^(rev_|thr_|qi_|msg_)/, "").slice(0, 7);
}

function fmtTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  return d.toLocaleString();
}

function hexToRgba(hex: string, alpha: number): string {
  const h = hex.replace("#", "");
  const r = parseInt(h.slice(0, 2), 16);
  const g = parseInt(h.slice(2, 4), 16);
  const b = parseInt(h.slice(4, 6), 16);
  return `rgba(${r}, ${g}, ${b}, ${alpha})`;
}

function threadColor(threadId: string): string {
  const idx = state.threads.findIndex((t) => t.id === threadId);
  if (idx >= 0) return COLORS[idx % COLORS.length];
  let h = 0;
  for (let i = 0; i < threadId.length; i++) h = (h * 31 + threadId.charCodeAt(i)) >>> 0;
  return COLORS[h % COLORS.length];
}

function toast(msg: string): void {
  toastEl.textContent = msg;
  toastEl.hidden = false;
  if (state.toastTimer) window.clearTimeout(state.toastTimer);
  state.toastTimer = window.setTimeout(() => {
    toastEl.hidden = true;
  }, 4000);
}

function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// --- Boot and refresh ---

async function boot(): Promise<void> {
  article = $("document");
  docScroll = $("doc-scroll");
  popover = $("selection-popover");
  modal = $("modal");
  modalTitle = $("modal-title");
  modalBody = $("modal-body");
  highlightStyle = $("highlight-style") as HTMLStyleElement;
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
    leafSpans: new Map(),
    refreshTimer: null,
    toastTimer: null,
  };
  $("doc-path").textContent = state.session.documentPath;
  setupListeners();
  await refreshAll(true);
  connectEvents();
}

function connectEvents(): void {
  const es = new EventSource("/api/events", { withCredentials: true });
  es.onmessage = (ev) => {
    let data: any;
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
    $("status-text").textContent = "Reconnecting to updates…";
  };
  es.onopen = () => {
    $("status-text").textContent = "";
  };
}

function scheduleRefresh(): void {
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

async function refreshAll(initial: boolean): Promise<void> {
  const [doc, threadsResp, revsResp] = await Promise.all([
    state.api.getDocument(),
    state.api.getThreads(),
    state.api.getRevisions(),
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

// --- Document rendering and outline ---

function renderDocument(): void {
  if (!state.doc) return;
  const prevTop = docScroll.scrollTop;
  const oldHash = article.dataset.hash;
  article.innerHTML = state.doc.html;
  article.dataset.hash = state.doc.contentHash;
  state.leafSpans = new Map();
  article.querySelectorAll<HTMLElement>("[data-leaf]").forEach((sp) => {
    const id = sp.dataset.leaf;
    if (id) state.leafSpans.set(id, sp);
  });
  // Keep selection highlight stable across re-renders where possible.
  if (oldHash && oldHash !== state.doc.contentHash) {
    docScroll.scrollTop = prevTop;
    state.lastSelection = null;
  }
}

function renderOutline(): void {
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

// --- Revision control and diff modal ---

function renderRevisionControl(): void {
  const sel = $("revision-select") as HTMLSelectElement;
  sel.innerHTML = "";
  for (const rev of state.revisions) {
    const opt = document.createElement("option");
    opt.value = rev.id;
    const summary = rev.summary || (rev.source === "agent" ? "Agent edit" : rev.source === "external" ? "External edit" : "Revision");
    opt.textContent = `${shortId(rev.id)} · ${rev.source} · ${summary} · ${fmtTime(rev.createdAt)}`;
    sel.appendChild(opt);
  }
  if (state.selectedRevisionId) sel.value = state.selectedRevisionId;
  sel.onchange = () => {
    state.selectedRevisionId = sel.value;
  };
  ($("view-diff-btn") as HTMLButtonElement).onclick = () => {
    if (state.selectedRevisionId) void openDiff(state.selectedRevisionId);
  };
  ($("restore-btn") as HTMLButtonElement).onclick = () => {
    if (state.selectedRevisionId) void restoreRevision(state.selectedRevisionId);
  };
}

async function openDiff(revId: string): Promise<void> {
  try {
    const detail: RevisionDetail = await state.api.getRevision(revId);
    modalTitle.textContent = `Revision ${shortId(detail.revision.id)} · ${detail.revision.source}${
      detail.revision.summary ? ` · ${detail.revision.summary}` : ""
    }`;
    modalBody.innerHTML = "";
    const meta = el("div", "msg-meta");
    meta.textContent = `Created ${fmtTime(detail.revision.createdAt)}` + (detail.parent ? ` · parent ${shortId(detail.parent.id)}` : " · initial");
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

async function restoreRevision(revId: string): Promise<void> {
  try {
    await state.api.restoreRevision(revId);
    modal.hidden = true;
    await refreshAll(false);
    toast(`Restored revision ${shortId(revId)} as a new revision`);
  } catch (e) {
    toast(`Restore failed: ${errorMessage(e)}`);
  }
}

function closeModal(): void {
  modal.hidden = true;
}

// --- Threads rail ---

function renderThreads(): void {
  const container = $("threads");
  container.innerHTML = "";
  $("thread-count").textContent = String(state.threads.length);
  if (state.threads.length === 0) {
    container.appendChild(el("div", "empty-rail", "Select text in the document to leave a comment."));
    return;
  }
  // Keep the rail in a stable creation order, with active thread visible.
  for (const th of state.threads) {
    container.appendChild(renderThreadCard(th));
  }
}

function renderThreadCard(th: ThreadView): HTMLElement {
  const card = el("div", "thread-card");
  card.dataset.threadId = th.id;
  card.style.setProperty("--thread-color", threadColor(th.id));
  if (state.activeThreadId === th.id) card.classList.add("active");
  if (th.status === "resolved") card.classList.add("resolved");

  card.addEventListener("click", (ev) => {
    const target = ev.target as HTMLElement;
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

  // Messages and queue state.
  const messages = el("div", "messages");
  const renderedQueue = new Set<string>();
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

function renderMessageBody(msg: Message): HTMLElement {
  const body = el("div", "msg-body markdown-body");
  if (msg.html) {
    body.innerHTML = msg.html;
  } else {
    body.textContent = msg.body;
  }
  return body;
}

function stateLabel(s: QueueItem["state"]): string {
  switch (s) {
    case "queued":
      return "Queued";
    case "resolving":
      return "Resolving…";
    case "running":
      return "Working…";
    case "needs_attention":
      return "Needs attention";
    case "failed":
      return "Failed";
    case "done":
      return "Done";
  }
}

function renderQueueState(th: ThreadView, item: QueueItem): HTMLElement {
  const box = el("div", "queue-box");
  const row = el("div", "queue-row");
  row.appendChild(el("span", `badge ${item.state}`, stateLabel(item.state)));
  if (item.comment && item.state !== "done") {
    const label = el("span", "msg-meta", `“${item.comment}”`);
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

function renderAttention(th: ThreadView, item: QueueItem, att: Attention): HTMLElement {
  if (att.kind === "permission") {
    const box = el("div", "attention-box");
    box.appendChild(el("div", "att-title", "Permission needed"));
    const perms = att.permissions || [];
    for (const p of perms) {
      const line = el("div");
      line.appendChild(document.createTextNode(`${p.action}: `));
      line.appendChild(el("code", "", (p.resources || []).join(", ")));
      if (p.message) line.appendChild(document.createTextNode(` — ${p.message}`));
      box.appendChild(line);
    }
    const row = el("div", "btn-row");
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
    row.appendChild(allow);
    row.appendChild(reject);
    box.appendChild(row);
    return box;
  }

  // Anchor attention.
  const box = el("div", "attention-box");
  box.appendChild(el("div", "att-title", "Anchor needs attention"));
  box.appendChild(el("div", "", att.message || "The highlighted text can no longer be identified."));
  const quote = el("div", "thread-quote", `Old highlight: “${th.anchor.quote}”`);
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

function renderEditCard(th: ThreadView, item: QueueItem, revId: string): HTMLElement {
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

function renderReplyForm(th: ThreadView): HTMLElement {
  const form = el("div", "reply-form");
  const ta = el("textarea");
  ta.placeholder = "Reply to this comment…";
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
    const sel = useSelection && state.lastSelection ? state.lastSelection.selection : undefined;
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

function setActiveThread(id: string | null): void {
  state.activeThreadId = id;
  document.querySelectorAll<HTMLElement>(".thread-card").forEach((card) => {
    card.classList.toggle("active", card.dataset.threadId === id);
  });
  updateHighlights();
  if (!id) return;
  const card = document.querySelector<HTMLElement>(`.thread-card[data-thread-id="${CSS.escape(id)}"]`);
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

// --- Highlights ---

function updateHighlights(): void {
  const anyWindow = window as any;
  const cssHighlights = anyWindow.CSS?.highlights;
  const HighlightCtor = anyWindow.Highlight;
  highlightStyle.textContent = "";
  if (!cssHighlights || !HighlightCtor || !state.doc) return;
  // Remove all our registered highlights.
  for (const name of Array.from(cssHighlights.keys() as Iterable<string>)) {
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
    highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(color, active ? 0.42 : 0.22)}; }\n`;
  }
}

// --- Selection and popover ---

function hidePopover(): void {
  popover.hidden = true;
  popover.innerHTML = "";
}

function handleSelection(): void {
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

function showPopover(sel: ResolvedSelection, rect: DOMRect): void {
  popover.innerHTML = "";
  popover.hidden = false;
  if (state.reattachThreadId) {
    const thId = state.reattachThreadId;
    const th = state.threads.find((t) => t.id === thId);
    const btn = el("button", "btn primary", `Reattach to “${(th?.anchor.quote || "comment").slice(0, 40)}”`);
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
      ta.placeholder = "Leave a comment…";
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

// --- Event listeners ---

function setupListeners(): void {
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
    const anyDoc = document as any;
    let range: Range | null = null;
    if (typeof anyDoc.caretRangeFromPoint === "function") {
      range = anyDoc.caretRangeFromPoint(ev.clientX, ev.clientY);
    }
    if (!range) return;
    const src = pointToSource(article, state.doc.map, range.startContainer, range.startOffset);
    if (src === null) return;
    const hit = state.threads.find(
      (t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end,
    );
    setActiveThread(hit ? hit.id : null);
  });

  document.addEventListener("mousedown", (ev) => {
    if (popover.hidden) return;
    if (popover.contains(ev.target as Node)) return;
    if (article.contains(ev.target as Node)) return;
    // Clicking elsewhere dismisses the popover but keeps lastSelection for reply attach.
    hidePopover();
  });
}

boot().catch((e) => {
  document.body.innerHTML = `<pre style="padding:20px;color:#b91c1c">Failed to start mdreview UI: ${String(e)}</pre>`;
});
