import {
  Api,
  type AgentContextUsage,
  type AgentView,
  type Attention,
  type CommentDraft,
  type DocumentView,
  type Message,
  type ModelOption,
  type ModelSelection,
  type QueueItem,
  type Revision,
  type RevisionDetail,
  type Session,
  type SessionSummary,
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
  sessions: SessionSummary[];
  doc: DocumentView | null;
  threads: ThreadView[];
  chat: ThreadView | null;
  drafts: CommentDraft[];
  railTab: "comments" | "chat";
  revisions: Revision[];
  activeThreadId: string | null;
  hoverThreadId: string | null;
  closedThreads: Set<string>;
  openedResolved: Set<string>;
  railCollapsed: boolean;
  theme: "light" | "dark";
  reattachThreadId: string | null;
  lastSelection: PopoverState | null;
  draftSelection: { start: number; end: number } | null;
  selectedRevisionId: string;
  leafSpans: Map<string, HTMLElement>;
  refreshTimer: number | null;
  toastTimer: number | null;
  agent: AgentView | null;
  pendingAgentRefresh: boolean;
  agentFollowupTimer: number | null;
}

const COLORS = ["#0065ff", "#8739b1", "#23a675", "#ff6b57", "#08b1ff", "#d97706", "#db2777", "#4f46e5"];

let state: State;
let article: HTMLElement;
let docScroll: HTMLElement;
let popover: HTMLElement;
let modal: HTMLElement;
let modalTitle: HTMLElement;
let modalBody: HTMLElement;
let highlightStyle: HTMLStyleElement;
let toastEl: HTMLElement;
let tooltip: HTMLElement;
let rail: HTMLElement;
let resizer: HTMLElement;
let agentPanel: HTMLElement;
let agentControlBusy = false;
let chatSending = false;
let sessionControlBusy = false;
let railWidth = 0;
let selectionCheckTimer: number | null = null;

const RAIL_WIDTH_KEY = "trees-rail-width";
const RAIL_MIN_WIDTH = 280;
const RAIL_MIN_DOC_WIDTH = 360;
const COMMENT_DRAFTS_KEY = "trees-comment-drafts";
const DRAFT_COLOR = "#d97706";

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
  tooltip = $("highlight-tooltip");
  rail = $("rail");
  resizer = $("rail-resizer");
  agentPanel = $("agent-panel");

  const resp = await fetch("/api/session", { credentials: "same-origin" });
  if (!resp.ok) throw new Error("could not load session");
  const payload = await resp.json();
  state = {
    api: new Api(payload.session.id),
    session: payload.session,
    sessions: [],
    doc: null,
    threads: [],
    chat: null,
    drafts: [],
    railTab: "comments",
    revisions: [],
    activeThreadId: null,
    hoverThreadId: null,
    closedThreads: new Set(),
    openedResolved: new Set(),
    railCollapsed: false,
    theme: "light",
    reattachThreadId: null,
    lastSelection: null,
    draftSelection: null,
    selectedRevisionId: "",
    leafSpans: new Map(),
    refreshTimer: null,
    toastTimer: null,
    agent: null,
    pendingAgentRefresh: false,
    agentFollowupTimer: null,
  };
  applyTheme(document.documentElement.dataset.theme === "dark" ? "dark" : "light", false);
  restoreRailWidth();
  setRailCollapsed(false);
  $("doc-path").textContent = state.session.documentPath;
  setupListeners();
  await migrateLocalCommentDrafts();
  await refreshAll(true);
  await refreshAgent();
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
    if (data.type === "agent") state.pendingAgentRefresh = true;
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

async function refreshAll(initial: boolean): Promise<void> {
  const api = state.api;
  const [doc, threadsResp, chatView, revsResp, historyResp, draftsResp] = await Promise.all([
    api.getDocument(),
    api.getThreads(),
    api.getChat(),
    api.getRevisions(),
    api.getHistory(),
    api.getDrafts(),
  ]);
  if (api !== state.api) return;
  state.sessions = historyResp.sessions;
  renderSessionBar();
  const prevTimelineCount =
    (state.chat ? state.chat.messages.length : 0) +
    state.threads.reduce((n, th) => n + th.messages.length, 0);
  const timelineCount =
    chatView.messages.length +
    threadsResp.threads.reduce((n, th) => n + th.messages.length, 0);
  state.chat = chatView;
  const docChanged = !state.doc || state.doc.contentHash !== doc.contentHash;
  const prevLatest = state.revisions.length ? state.revisions[0].id : "";
  const prevStatus = new Map(state.threads.map((t) => [t.id, t.status]));
  const prevMessageCounts = new Map(state.threads.map((t) => [t.id, t.messages.length]));
  state.doc = doc;
  state.threads = threadsResp.threads;
  state.revisions = revsResp.revisions;
  const preserveDraftKeys = new Set<string>();
  const preservedDrafts = new Map<string, CommentDraft>();
  if (pendingDraftSave && pendingDraftSave.sessionID === state.session.id) {
    const key = localDraftKey(pendingDraftSave.start, pendingDraftSave.end);
    preserveDraftKeys.add(key);
    if (pendingDraftSave.text.trim()) {
      preservedDrafts.set(key, { start: pendingDraftSave.start, end: pendingDraftSave.end, text: pendingDraftSave.text });
    }
  }
  if (state.draftSelection) {
    const key = localDraftKey(state.draftSelection.start, state.draftSelection.end);
    preserveDraftKeys.add(key);
    const local = state.drafts.find((d) => d.start === state.draftSelection!.start && d.end === state.draftSelection!.end);
    if (local) preservedDrafts.set(key, local);
  }
  state.drafts = draftsResp.drafts.filter((d) => !preserveDraftKeys.has(localDraftKey(d.start, d.end)));
  for (const draft of preservedDrafts.values()) state.drafts.push(draft);
  state.drafts.sort((a, b) => a.start - b.start || a.end - b.end);
  for (const th of state.threads) {
    const prev = prevStatus.get(th.id);
    if (prev === "open" && th.status === "resolved") {
      // Resolving closes a comment automatically and drops focus.
      state.openedResolved.delete(th.id);
      if (state.activeThreadId === th.id) state.activeThreadId = null;
    } else if (prev === "resolved" && th.status === "open") {
      // Reopening opens it automatically.
      state.closedThreads.delete(th.id);
      state.openedResolved.delete(th.id);
    }
    const prevCount = prevMessageCounts.get(th.id);
    if (prevCount !== undefined && th.messages.length > prevCount) {
      // A new reply opens the comment automatically, even if it was collapsed.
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
  renderChat(timelineCount > prevTimelineCount);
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
  hideHighlightHover();
  tooltip.hidden = true;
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
  const restoreBtn = $("restore-btn") as HTMLButtonElement;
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
  ($("view-diff-btn") as HTMLButtonElement).onclick = () => {
    if (state.selectedRevisionId) void openDiff(state.selectedRevisionId);
  };
  restoreBtn.onclick = () => {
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

async function restoreRevision(revId: string, successMessage?: string): Promise<void> {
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

function closeModal(): void {
  modal.hidden = true;
}

// --- Threads rail ---

function renderThreads(): void {
  const container = $("threads");
  container.innerHTML = "";
  $("thread-count").textContent = String(state.threads.length);
  $("rail-toggle-count").textContent = String(state.threads.length);
  if (state.threads.length === 0) {
    container.appendChild(el("div", "empty-rail", "Select text in the document to leave a comment. Highlights in the document open their comment thread."));
    return;
  }
  // Keep the rail in a stable creation order, with active thread visible.
  for (const th of state.threads) {
    container.appendChild(renderThreadCard(th));
  }
}

type ChatTimelineEntry =
  | { type: "chat"; at: number; order: number; msg: Message }
  | { type: "comment"; at: number; order: number; th: ThreadView; msg: Message }
  | { type: "queue"; at: number; order: number; th: ThreadView; item: QueueItem };

function fmtSessionDate(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  return d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

function sessionCounts(s: SessionSummary): string {
  return `${s.commentCount} comment${s.commentCount === 1 ? "" : "s"} · ${s.chatCount} chat`;
}

function renderSessionBar(): void {
  const sel = $("session-select") as HTMLSelectElement;
  const clearBtn = $("clear-session-btn") as HTMLButtonElement;
  sel.innerHTML = "";
  const current = state.sessions.find((s) => s.active);
  const past = state.sessions.filter((s) => !s.active);
  if (current) {
    const opt = document.createElement("option");
    opt.value = current.id;
    opt.textContent = `Current · ${fmtSessionDate(current.createdAt)} · ${sessionCounts(current)}`;
    sel.appendChild(opt);
  } else {
    const opt = document.createElement("option");
    opt.value = state.session.id;
    opt.textContent = `Current · ${fmtSessionDate(state.session.createdAt)}`;
    sel.appendChild(opt);
  }
  if (past.length > 0) {
    const group = document.createElement("optgroup");
    group.label = "Past sessions";
    for (const s of past) {
      const opt = document.createElement("option");
      opt.value = s.id;
      opt.textContent = `${fmtSessionDate(s.createdAt)} · ${sessionCounts(s)}`;
      group.appendChild(opt);
    }
    sel.appendChild(group);
  }
  sel.value = state.session.id;
  sel.disabled = sessionControlBusy || past.length === 0;
  clearBtn.disabled = sessionControlBusy;
  sel.title = current ? `Session created ${fmtTime(current.createdAt)}` : "";
}

function openConfirmModal(title: string, message: string, confirmLabel: string, onConfirm: () => void): void {
  modalTitle.textContent = title;
  modalBody.innerHTML = "";
  modalBody.appendChild(el("div", "agent-panel-note", message));
  const actions = el("div", "modal-actions");
  const cancel = el("button", "btn", "Cancel");
  cancel.type = "button";
  cancel.onclick = () => closeModal();
  const confirm = el("button", "btn primary", confirmLabel);
  confirm.type = "button";
  confirm.onclick = () => {
    closeModal();
    onConfirm();
  };
  actions.appendChild(cancel);
  actions.appendChild(confirm);
  modalBody.appendChild(actions);
  modal.hidden = false;
  confirm.focus();
}

function resetSessionState(sess: Session): void {
  state.session = sess;
  state.api = new Api(sess.id);
  state.sessions = [];
  state.doc = null;
  state.threads = [];
  state.chat = null;
  state.drafts = [];
  state.revisions = [];
  state.activeThreadId = null;
  state.hoverThreadId = null;
  state.closedThreads = new Set();
  state.openedResolved = new Set();
  state.reattachThreadId = null;
  state.lastSelection = null;
  state.selectedRevisionId = "";
  state.agent = null;
  state.pendingAgentRefresh = false;
  if (state.agentFollowupTimer !== null) {
    window.clearTimeout(state.agentFollowupTimer);
    state.agentFollowupTimer = null;
  }
  closeModal();
  hidePopover();
  hideHighlightHover();
  setAgentPanelOpen(false);
  $("doc-path").textContent = sess.documentPath;
}

async function applySessionChange(resp: { session: Session; references: unknown }): Promise<void> {
  resetSessionState(resp.session);
  await refreshAll(true);
  await refreshAgent();
}

async function clearSessionAction(): Promise<void> {
  if (sessionControlBusy) return;
  openConfirmModal(
    "Clear session",
    "Archive this session and start a new one with fresh agent context. The current session stays available under Past sessions.",
    "Clear session",
    () => {
      void (async () => {
        sessionControlBusy = true;
        renderSessionBar();
        try {
          const resp = await state.api.clearSession();
          await applySessionChange(resp);
          toast("Started a new session");
        } catch (e) {
          toast(`Clear session failed: ${errorMessage(e)}`);
        } finally {
          sessionControlBusy = false;
          renderSessionBar();
        }
      })();
    },
  );
}

async function activateSessionAction(sessionId: string): Promise<void> {
  if (sessionControlBusy || sessionId === state.session.id) {
    renderSessionBar();
    return;
  }
  sessionControlBusy = true;
  renderSessionBar();
  try {
    const resp = await state.api.activateSession(sessionId);
    await applySessionChange(resp);
    toast("Switched session");
  } catch (e) {
    toast(`Could not switch session: ${errorMessage(e)}`);
  } finally {
    sessionControlBusy = false;
    renderSessionBar();
  }
}

function renderChatCommentEntry(th: ThreadView, msg: Message): HTMLElement {
  const entry = el("div", `chat-context-entry ${msg.author}`);
  entry.style.setProperty("--thread-color", threadColor(th.id));
  entry.tabIndex = 0;
  entry.title = "Open comment thread";
  const label = msg.author === "user" ? "Comment" : "Agent reply";
  const quote = th.anchor.quote || "Highlighted passage";
  const meta = el("div", "msg-meta chat-context-meta");
  meta.textContent = `${label} · “${quote.length > 70 ? quote.slice(0, 70) + "…" : quote}”`;
  entry.appendChild(meta);
  if (msg.body) entry.appendChild(renderMessageBody(msg));
  if (msg.revisionId) {
    const rev = state.revisions.find((r) => r.id === msg.revisionId);
    const edit = el("div", "chat-context-edit");
    edit.appendChild(document.createTextNode(`Document edit: ${rev?.summary || "Revised the document"}`));
    const view = el("button", "btn", "View diff");
    view.type = "button";
    view.onclick = (ev) => {
      ev.stopPropagation();
      void openDiff(msg.revisionId!);
    };
    edit.appendChild(view);
    entry.appendChild(edit);
  }
  const open = () => setActiveThread(th.id);
  entry.onclick = (ev) => {
    if ((ev.target as HTMLElement).closest("button")) return;
    open();
  };
  entry.onkeydown = (ev) => {
    if (ev.key === "Enter" || ev.key === " ") {
      ev.preventDefault();
      open();
    }
  };
  return entry;
}

function renderChat(scrollToBottom = false): void {
  const container = $("chat-messages");
  const chat = state.chat;
  container.innerHTML = "";
  const hasComments = state.threads.some((th) => th.messages.length > 0 || th.queueItems.length > 0);
  if (!chat || (chat.messages.length === 0 && chat.queueItems.length === 0 && !hasComments)) {
    container.appendChild(el("div", "empty-rail", "Chat with the agent about this document. It shares context with your comments and their answers."));
    return;
  }
  const entries: ChatTimelineEntry[] = [];
  let order = 0;
  if (chat) {
    for (const msg of chat.messages) {
      entries.push({ type: "chat", at: Date.parse(msg.createdAt) || 0, order: order++, msg });
    }
    for (const item of chat.queueItems) {
      if (item.state !== "done" || item.attention || item.error) {
        entries.push({ type: "queue", at: Date.parse(item.createdAt) || 0, order: order++, th: chat, item });
      }
    }
  }
  for (const th of state.threads) {
    for (const msg of th.messages) {
      if (msg.author === "agent" && !msg.body && !msg.revisionId) continue;
      entries.push({ type: "comment", at: Date.parse(msg.createdAt) || 0, order: order++, th, msg });
    }
    for (const item of th.queueItems) {
      if (item.state !== "done" || item.attention || item.error) {
        entries.push({ type: "queue", at: Date.parse(item.createdAt) || 0, order: order++, th, item });
      }
    }
  }
  entries.sort((a, b) => a.at - b.at || a.order - b.order);
  const wrap = el("div", "messages");
  const renderedEdits = new Set<string>();
  for (const entry of entries) {
    if (entry.type === "chat") {
      if (!chat) continue;
      const msg = entry.msg;
      if (msg.author === "user") {
        const m = el("div", "msg user");
        m.appendChild(el("div", "msg-meta", "You"));
        m.appendChild(renderMessageBody(msg));
        wrap.appendChild(m);
      } else {
        if (msg.body) {
          const m = el("div", "msg agent");
          m.appendChild(el("div", "msg-meta", "Agent"));
          m.appendChild(renderMessageBody(msg));
          wrap.appendChild(m);
        }
        if (msg.revisionId && !renderedEdits.has(msg.revisionId)) {
          renderedEdits.add(msg.revisionId);
          const item = chat.queueItems.find((it) => it.id === msg.queueItemId || it.resultRevisionId === msg.revisionId) || null;
          wrap.appendChild(renderEditCard(chat, item, msg.revisionId));
        }
      }
    } else if (entry.type === "comment") {
      wrap.appendChild(renderChatCommentEntry(entry.th, entry.msg));
    } else {
      const box = el("div", "chat-context-entry queue");
      box.style.setProperty("--thread-color", threadColor(entry.th.id));
      box.appendChild(renderQueueState(entry.th, entry.item));
      box.onclick = (ev) => {
        if ((ev.target as HTMLElement).closest("button, textarea, input, a")) return;
        setActiveThread(entry.th.id);
      };
      wrap.appendChild(box);
    }
  }
  container.appendChild(wrap);
  if (state.railTab === "chat" && scrollToBottom) container.scrollTop = container.scrollHeight;
}

function setRailTab(tab: "comments" | "chat"): void {
  state.railTab = tab;
  $("comments-pane").hidden = tab !== "comments";
  $("chat-pane").hidden = tab !== "chat";
  for (const name of ["comments", "chat"] as const) {
    const btn = $(`tab-${name}`);
    const active = name === tab;
    btn.classList.toggle("active", active);
    btn.setAttribute("aria-selected", String(active));
  }
  if (tab === "chat") {
    renderChat(true);
    const input = $("chat-input") as HTMLTextAreaElement;
    input.focus();
  }
}

async function sendChatMessage(): Promise<void> {
  if (chatSending) return;
  const input = $("chat-input") as HTMLTextAreaElement;
  const text = input.value.trim();
  if (!text) return;
  chatSending = true;
  const btn = $("chat-send") as HTMLButtonElement;
  btn.disabled = true;
  try {
    await state.api.sendChatMessage(text);
    input.value = "";
    await refreshAll(false);
  } catch (e) {
    toast(errorMessage(e));
  } finally {
    chatSending = false;
    btn.disabled = false;
  }
}

function updateThreadToggleButton(btn: HTMLButtonElement, closed: boolean): void {
  const label = closed ? "Open comment" : "Close comment";
  btn.setAttribute("aria-expanded", String(!closed));
  btn.setAttribute("aria-label", label);
  btn.title = label;
  btn.innerHTML = "";
  const chevron = el("span", "thread-toggle-chevron", closed ? "▸" : "▾");
  chevron.setAttribute("aria-hidden", "true");
  btn.appendChild(chevron);
}

// Comments open and close automatically: unresolved threads are open, resolved
// threads are closed, and new replies open their thread. The usual Open/Close
// control on each card can still override that state manually.
function isThreadClosed(th: ThreadView): boolean {
  if (state.closedThreads.has(th.id)) return true;
  if (th.status === "resolved") {
    return !state.openedResolved.has(th.id) && state.activeThreadId !== th.id;
  }
  return false;
}

function applyThreadOpenState(): void {
  for (const th of state.threads) {
    const card = document.querySelector<HTMLElement>(`.thread-card[data-thread-id="${CSS.escape(th.id)}"]`);
    if (!card) continue;
    const closed = isThreadClosed(th);
    card.classList.toggle("closed", closed);
    const body = card.querySelector<HTMLElement>(".thread-body");
    if (body) body.hidden = closed;
    const btn = card.querySelector<HTMLButtonElement>(".thread-toggle");
    if (btn) updateThreadToggleButton(btn, closed);
  }
}

function setThreadClosed(th: ThreadView, closed: boolean): void {
  if (closed) {
    state.closedThreads.add(th.id);
    state.openedResolved.delete(th.id);
  } else {
    state.closedThreads.delete(th.id);
    if (th.status === "resolved") state.openedResolved.add(th.id);
  }
  applyThreadOpenState();
}

function renderThreadCard(th: ThreadView): HTMLElement {
  const card = el("div", "thread-card");
  card.dataset.threadId = th.id;
  card.style.setProperty("--thread-color", threadColor(th.id));
  if (state.activeThreadId === th.id) card.classList.add("active");
  if (th.status === "resolved") card.classList.add("resolved");
  const closed = isThreadClosed(th);
  if (closed) card.classList.add("closed");

  card.addEventListener("click", (ev) => {
    const target = ev.target as HTMLElement;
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

  // Messages and queue state in chronological order.
  const messages = el("div", "messages");
  const entries: ChatTimelineEntry[] = [];
  let order = 0;
  for (const msg of th.messages) {
    entries.push({ type: "comment", at: Date.parse(msg.createdAt) || 0, order: order++, th, msg });
  }
  for (const item of th.queueItems) {
    if (item.state !== "done" || item.attention || item.error) {
      entries.push({ type: "queue", at: Date.parse(item.createdAt) || 0, order: order++, th, item });
    }
  }
  entries.sort((a, b) => a.at - b.at || a.order - b.order);
  const renderedEdits = new Set<string>();
  for (const entry of entries) {
    if (entry.type === "queue") {
      messages.appendChild(renderQueueState(entry.th, entry.item));
      continue;
    }
    if (entry.type !== "comment") continue;
    const msg = entry.msg;
    if (msg.author === "user") {
      const m = el("div", "msg user");
      m.appendChild(el("div", "msg-meta", "You"));
      m.appendChild(renderMessageBody(msg));
      messages.appendChild(m);
      continue;
    }
    if (msg.body) {
      const m = el("div", "msg agent");
      m.appendChild(el("div", "msg-meta", "Agent"));
      m.appendChild(renderMessageBody(msg));
      messages.appendChild(m);
    }
    if (msg.revisionId && !renderedEdits.has(msg.revisionId)) {
      renderedEdits.add(msg.revisionId);
      const item = th.queueItems.find((it) => it.id === msg.queueItemId || it.resultRevisionId === msg.revisionId) || null;
      messages.appendChild(renderEditCard(th, item, msg.revisionId));
    }
  }
  for (const item of th.queueItems) {
    if (item.resultRevisionId && !renderedEdits.has(item.resultRevisionId)) {
      renderedEdits.add(item.resultRevisionId);
      messages.appendChild(renderEditCard(th, item, item.resultRevisionId));
    }
  }
  body.appendChild(messages);

  if (th.status === "open") {
    body.appendChild(renderReplyForm(th));
  }
  card.appendChild(body);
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

function renderEditCard(th: ThreadView, item: QueueItem | null, revId: string): HTMLElement {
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
  // Restoring an edit's own revision is a no-op when it is already current, so
  // this control reverts the change: it restores the revision the edit was
  // based on. This is what "Restore" on a change is expected to do.
  const baseRevId = item?.baseRevisionId || rev?.parentId || "";
  const revert = el("button", "btn", "Revert");
  revert.disabled = !baseRevId;
  revert.title = baseRevId
    ? `Restore the document to before this change (revision ${shortId(baseRevId)})`
    : "No earlier revision to restore";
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
  let replying = false;
  const submitReply = async (ev?: Event) => {
    ev?.stopPropagation();
    if (replying) return;
    const text = ta.value.trim();
    if (!text) return;
    const sel = useSelection && state.lastSelection ? state.lastSelection.selection : undefined;
    replying = true;
    send.disabled = true;
    try {
      const updated = await state.api.reply(th.id, text, sel);
      ta.value = "";
      await refreshAll(false);
      setActiveThread(updated.id);
    } catch (e) {
      toast(errorMessage(e));
    } finally {
      replying = false;
      send.disabled = false;
    }
  };
  send.onclick = (ev) => void submitReply(ev);
  ta.addEventListener("keydown", (ev) => {
    const ke = ev as KeyboardEvent;
    if (ke.key === "Enter" && !ke.shiftKey && !ke.isComposing) {
      ev.preventDefault();
      void submitReply(ev);
    }
  });
  row.appendChild(send);
  row.appendChild(attach);
  form.appendChild(row);
  form.appendChild(el("div", "comment-hint", "Enter sends · Shift+Enter newline"));
  form.addEventListener("click", (ev) => ev.stopPropagation());
  return form;
}

function setActiveThread(id: string | null): void {
  state.activeThreadId = id;
  document.querySelectorAll<HTMLElement>(".thread-card").forEach((card) => {
    card.classList.toggle("active", card.dataset.threadId === id);
  });
  if (id) {
    // Focusing a thread opens it and reveals the comments rail; a focused
    // resolved thread opens for inspection and closes again when unfocused.
    state.closedThreads.delete(id);
    setRailCollapsed(false);
    setRailTab("comments");
  }
  applyThreadOpenState();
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

function setRailCollapsed(collapsed: boolean): void {
  state.railCollapsed = collapsed;
  rail.classList.toggle("collapsed", collapsed);
  const btn = $("rail-toggle");
  btn.classList.toggle("active", !collapsed);
  btn.setAttribute("aria-expanded", String(!collapsed));
}

function railBounds(): { min: number; max: number } {
  const outline = $("outline");
  const outlineWidth = outline.classList.contains("collapsed") ? 0 : outline.getBoundingClientRect().width;
  return {
    min: RAIL_MIN_WIDTH,
    max: Math.max(RAIL_MIN_WIDTH, Math.floor(window.innerWidth - outlineWidth - RAIL_MIN_DOC_WIDTH)),
  };
}

function applyRailWidth(width: number, persist = false): void {
  const { min, max } = railBounds();
  const clamped = Math.round(Math.min(max, Math.max(min, width)));
  rail.style.setProperty("--rail-width", `${clamped}px`);
  resizer.setAttribute("aria-valuenow", String(clamped));
  resizer.setAttribute("aria-valuemin", String(min));
  resizer.setAttribute("aria-valuemax", String(max));
  if (persist) localStorage.setItem(RAIL_WIDTH_KEY, String(clamped));
}

function restoreRailWidth(): void {
  const stored = Number(localStorage.getItem(RAIL_WIDTH_KEY));
  const cssDefault = parseFloat(getComputedStyle(document.documentElement).getPropertyValue("--rail-width"));
  railWidth = stored > 0 ? stored : cssDefault > 0 ? cssDefault : 392;
  applyRailWidth(railWidth);
}

const SUN_ICON = `<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="12" cy="12" r="4.2"/><path d="M12 2.5v2M12 19.5v2M4.6 4.6l1.4 1.4M18 18l1.4 1.4M2.5 12h2M19.5 12h2M4.6 19.4 6 18M18 6l1.4-1.4"/></svg>`;
const MOON_ICON = `<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="2" stroke-linejoin="round"><path d="M20 14.5A8.5 8.5 0 0 1 9.5 4 8.5 8.5 0 1 0 20 14.5Z"/></svg>`;

function applyTheme(theme: "light" | "dark", persist = true): void {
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
      // Ignore storage failures.
    }
  }
}

// --- Comment drafts ---

interface PendingDraftSave {
  api: Api;
  sessionID: string;
  start: number;
  end: number;
  text: string;
}

let pendingDraftSave: PendingDraftSave | null = null;
let draftSaveTimer: number | null = null;
let draftSaveChain: Promise<void> = Promise.resolve();

function localDraftKey(start: number, end: number): string {
  return `${start}:${end}`;
}

function loadCommentDraft(start: number, end: number): string {
  const draft = state.drafts.find((d) => d.start === start && d.end === end);
  return draft ? draft.text : "";
}

function setLocalCommentDraft(start: number, end: number, text: string): void {
  const idx = state.drafts.findIndex((d) => d.start === start && d.end === end);
  if (text.trim()) {
    if (idx >= 0) state.drafts[idx] = { start, end, text };
    else state.drafts.push({ start, end, text });
    state.drafts.sort((a, b) => a.start - b.start || a.end - b.end);
  } else if (idx >= 0) {
    state.drafts.splice(idx, 1);
  }
}

function enqueueDraftOperation(op: () => Promise<void>): void {
  draftSaveChain = draftSaveChain.then(op, op).catch((e) => {
    toast(`Draft update failed: ${errorMessage(e)}`);
  });
}

function flushDraftSave(): void {
  if (draftSaveTimer !== null) {
    window.clearTimeout(draftSaveTimer);
    draftSaveTimer = null;
  }
  const pending = pendingDraftSave;
  pendingDraftSave = null;
  if (!pending) return;
  enqueueDraftOperation(async () => {
    if (pending.text.trim()) await pending.api.saveDraft(pending.start, pending.end, pending.text);
    else await pending.api.deleteDraft(pending.start, pending.end);
  });
}

function scheduleDraftSave(api: Api, sessionID: string, start: number, end: number, text: string): void {
  pendingDraftSave = { api, sessionID, start, end, text };
  if (draftSaveTimer !== null) window.clearTimeout(draftSaveTimer);
  draftSaveTimer = window.setTimeout(() => {
    draftSaveTimer = null;
    flushDraftSave();
  }, 250);
}

function cancelPendingDraftSave(sessionID: string, start: number, end: number): void {
  if (!pendingDraftSave || pendingDraftSave.sessionID !== sessionID || pendingDraftSave.start !== start || pendingDraftSave.end !== end) return;
  if (draftSaveTimer !== null) {
    window.clearTimeout(draftSaveTimer);
    draftSaveTimer = null;
  }
  pendingDraftSave = null;
}

async function migrateLocalCommentDrafts(): Promise<void> {
  let raw: string | null = null;
  try {
    raw = localStorage.getItem(COMMENT_DRAFTS_KEY);
  } catch {
    return;
  }
  if (!raw) return;
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return;
  }
  if (!parsed || typeof parsed !== "object") return;
  const remaining: Record<string, string> = {};
  for (const [key, value] of Object.entries(parsed as Record<string, unknown>)) {
    if (typeof value !== "string" || !value.trim()) continue;
    const parts = key.split(":");
    if (parts.length !== 3) {
      remaining[key] = value;
      continue;
    }
    const start = Number(parts[1]);
    const end = Number(parts[2]);
    if (!Number.isInteger(start) || !Number.isInteger(end) || start < 0 || end <= start) {
      remaining[key] = value;
      continue;
    }
    try {
      await new Api(parts[0]).saveDraft(start, end, value);
    } catch {
      remaining[key] = value;
    }
  }
  try {
    if (Object.keys(remaining).length > 0) localStorage.setItem(COMMENT_DRAFTS_KEY, JSON.stringify(remaining));
    else localStorage.removeItem(COMMENT_DRAFTS_KEY);
  } catch {
    // Ignore storage failures.
  }
}

function draftAtSource(src: number): CommentDraft | null {
  if (!state.doc) return null;
  return state.drafts.find((d) => src >= d.start && src <= d.end) || null;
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
    const fillAlpha = active ? (dark ? 0.46 : 0.34) : hover ? (dark ? 0.38 : 0.28) : dark ? 0.24 : 0.17;
    const lineAlpha = active ? 0.95 : hover ? 0.85 : dark ? 0.75 : 0.6;
    const thick = active ? 3 : hover ? 2.5 : 2;
    highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(color, fillAlpha)}; text-decoration-line: underline; text-decoration-style: solid; text-decoration-color: ${hexToRgba(color, lineAlpha)}; text-decoration-thickness: ${thick}px; text-decoration-skip-ink: none; }\n`;
  }
  let savedDraftIndex = 0;
  for (const draft of state.drafts) {
    if (state.draftSelection && draft.start === state.draftSelection.start && draft.end === state.draftSelection.end) continue;
    const ranges = sourceRangeToDomRanges(article, state.doc.map, draft.start, draft.end);
    if (ranges.length === 0) continue;
    const name = `trees-draft-saved-${savedDraftIndex++}`;
    cssHighlights.set(name, new HighlightCtor(...ranges));
    highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(DRAFT_COLOR, dark ? 0.3 : 0.18)}; text-decoration-line: underline; text-decoration-style: dashed; text-decoration-color: ${hexToRgba(DRAFT_COLOR, dark ? 0.95 : 0.85)}; text-decoration-thickness: 2px; text-decoration-skip-ink: none; }\n`;
  }
  if (state.draftSelection) {
    const ranges = sourceRangeToDomRanges(article, state.doc.map, state.draftSelection.start, state.draftSelection.end);
    if (ranges.length > 0) {
      const name = "trees-draft";
      cssHighlights.set(name, new HighlightCtor(...ranges));
      highlightStyle.textContent += `::highlight(${name}) { background-color: ${hexToRgba(DRAFT_COLOR, dark ? 0.44 : 0.28)}; text-decoration-line: underline; text-decoration-style: solid; text-decoration-color: ${hexToRgba(DRAFT_COLOR, 0.92)}; text-decoration-thickness: 2.5px; text-decoration-skip-ink: none; }\n`;
    }
  }
}

// --- Highlight hover/peek ---

function rangeAtPoint(x: number, y: number): Range | null {
  const anyDoc = document as any;
  if (typeof anyDoc.caretRangeFromPoint === "function") {
    return anyDoc.caretRangeFromPoint(x, y) as Range | null;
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

function threadAtPoint(x: number, y: number): ThreadView | null {
  if (!state.doc) return null;
  const under = document.elementFromPoint(x, y);
  if (!under || !article.contains(under) || !under.closest("[data-leaf]")) return null;
  const range = rangeAtPoint(x, y);
  if (!range || !article.contains(range.startContainer)) return null;
  const src = pointToSource(article, state.doc.map, range.startContainer, range.startOffset);
  if (src === null) return null;
  return state.threads.find((t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end) || null;
}

function hideHighlightHover(): void {
  if (state.hoverThreadId !== null) {
    state.hoverThreadId = null;
    updateHighlights();
  }
  article.classList.remove("over-highlight", "over-draft");
  tooltip.hidden = true;
}

function renderHighlightTooltip(th: ThreadView): void {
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
  const preview = (last && last.body) || "";
  if (preview) {
    const clean = preview
      .replace(/[#*`>_~[\]()]/g, " ")
      .replace(/\s+/g, " ")
      .trim()
      .slice(0, 150);
    if (clean) tooltip.appendChild(el("div", "hl-tip-body", clean));
  }
}

function handleArticleMouseMove(ev: MouseEvent): void {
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
    const range = rangeAtPoint(ev.clientX, ev.clientY);
    const src = range && article.contains(range.startContainer) ? pointToSource(article, state.doc.map, range.startContainer, range.startOffset) : null;
    article.classList.toggle("over-draft", src !== null && !!draftAtSource(src));
    tooltip.hidden = true;
    return;
  }
  article.classList.remove("over-draft");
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

// --- Selection and popover ---

function hidePopover(): void {
  popover.hidden = true;
  popover.innerHTML = "";
  flushDraftSave();
  if (state.draftSelection) {
    state.draftSelection = null;
    updateHighlights();
  }
}

function handleSelection(): void {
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

function positionPopover(rect: DOMRect): void {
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

function showCommentForm(sel: ResolvedSelection, draftSessionID: string, rect: DOMRect): void {
  popover.hidden = false;
  popover.innerHTML = "";
  state.draftSelection = { start: sel.start, end: sel.end };
  updateHighlights();
  const api = state.api;
  const form = el("div", "pop-form");
  const ta = document.createElement("textarea");
  ta.placeholder = "Leave a comment…";
  ta.value = loadCommentDraft(sel.start, sel.end);
  ta.addEventListener("input", () => {
    setLocalCommentDraft(sel.start, sel.end, ta.value);
    scheduleDraftSave(api, draftSessionID, sel.start, sel.end, ta.value);
  });
  const hint = el("div", "comment-hint", "Enter sends · Shift+Enter newline");
  const row = el("div", "btn-row");
  const submit = el("button", "btn primary", "Comment");
  const cancel = el("button", "btn", "Cancel");
  const discard = el("button", "btn danger", "Discard");
  discard.title = "Delete saved draft";
  let submitting = false;
  const submitComment = async (e?: Event) => {
    e?.stopPropagation();
    if (submitting) return;
    const text = ta.value.trim();
    if (!text) return;
    submitting = true;
    submit.disabled = true;
    try {
      const th = await api.createComment(sel.start, sel.end, text);
      cancelPendingDraftSave(draftSessionID, sel.start, sel.end);
      setLocalCommentDraft(sel.start, sel.end, "");
      enqueueDraftOperation(() => api.deleteDraft(sel.start, sel.end));
      hidePopover();
      state.lastSelection = null;
      window.getSelection()?.removeAllRanges();
      await refreshAll(false);
      setActiveThread(th.id);
    } catch (err) {
      toast(errorMessage(err));
    } finally {
      submitting = false;
      submit.disabled = false;
    }
  };
  submit.onclick = (e) => void submitComment(e);
  ta.addEventListener("keydown", (ev) => {
    const ke = ev as KeyboardEvent;
    if (ke.key === "Enter" && !ke.shiftKey && !ke.isComposing) {
      ev.preventDefault();
      void submitComment(ev);
    }
  });
  cancel.onclick = (e) => {
    e.stopPropagation();
    hidePopover();
  };
  discard.onclick = (e) => {
    e.stopPropagation();
    cancelPendingDraftSave(draftSessionID, sel.start, sel.end);
    ta.value = "";
    setLocalCommentDraft(sel.start, sel.end, "");
    enqueueDraftOperation(() => api.deleteDraft(sel.start, sel.end));
    hidePopover();
  };
  row.appendChild(submit);
  row.appendChild(discard);
  row.appendChild(cancel);
  form.appendChild(ta);
  form.appendChild(hint);
  form.appendChild(row);
  popover.appendChild(form);
  positionPopover(rect);
  ta.focus();
}

function showPopover(sel: ResolvedSelection, rect: DOMRect): void {
  popover.innerHTML = "";
  popover.hidden = false;
  flushDraftSave();
  if (state.draftSelection) {
    state.draftSelection = null;
    updateHighlights();
  }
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
      showCommentForm(sel, state.session.id, rect);
    };
    popover.appendChild(commentBtn);
  }
  positionPopover(rect);
}
// --- Agent context controls ---

function fmtTokens(n: number): string {
  if (!isFinite(n) || n <= 0) return "0";
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(2).replace(/\.?0+$/, "")}M`;
  if (n >= 1000) return `${(n / 1000).toFixed(1).replace(/\.0$/, "")}k`;
  return String(Math.round(n));
}

function modelKey(providerId: string, modelId: string): string {
  return JSON.stringify([providerId, modelId]);
}

function parseModelKey(value: string): [string, string] | null {
  try {
    const parsed = JSON.parse(value);
    if (Array.isArray(parsed) && parsed.length === 2 && typeof parsed[0] === "string" && typeof parsed[1] === "string") {
      return [parsed[0], parsed[1]];
    }
  } catch {
    // Ignore malformed option values.
  }
  return null;
}

function findAgentModel(agent: AgentView | null, sel?: ModelSelection): ModelOption | undefined {
  if (!agent || !sel) return undefined;
  return agent.models.find((m) => m.providerId === sel.providerId && m.modelId === sel.modelId);
}

function agentModelName(agent: AgentView | null): string {
  const sel = agent?.current;
  if (!sel) return "Agent";
  const opt = findAgentModel(agent, sel);
  return opt?.name || sel.modelId || "Agent";
}

function variantLabel(v: string): string {
  if (!v) return "Default";
  return v.charAt(0).toUpperCase() + v.slice(1);
}

function contextPercent(ctx?: AgentContextUsage): number | null {
  if (!ctx || !ctx.available || !ctx.max || ctx.max <= 0) return null;
  return Math.max(0, Math.min(100, Math.round((ctx.used / ctx.max) * 100)));
}

function isContextWarning(ctx?: AgentContextUsage): boolean {
  if (!ctx || !ctx.available || !ctx.max || ctx.max <= 0) return false;
  if (ctx.used / ctx.max >= 0.8) return true;
  return !!ctx.compactionTrigger && ctx.used >= ctx.compactionTrigger;
}

function isContextDanger(ctx?: AgentContextUsage): boolean {
  return !!ctx && ctx.available && ctx.max > 0 && ctx.used / ctx.max >= 0.95;
}

async function refreshAgent(): Promise<void> {
  const api = state.api;
  try {
    const view = await api.getAgent();
    if (api !== state.api) return;
    state.agent = view;
    renderAgent();
  } catch (e) {
    if (api !== state.api) return;
    if (!state.agent) {
      state.agent = {
        available: false,
        busy: false,
        pending: 0,
        compacting: false,
        canCompact: false,
        compactReason: "Agent state unavailable",
        models: [],
        error: errorMessage(e),
      };
    }
    renderAgent();
  }
  scheduleAgentFollowup();
}

function scheduleAgentFollowup(): void {
  if (state.agentFollowupTimer !== null) {
    window.clearTimeout(state.agentFollowupTimer);
    state.agentFollowupTimer = null;
  }
  const agent = state.agent;
  if (!agent || (!agent.compacting && !agent.busy)) return;
  state.agentFollowupTimer = window.setTimeout(async () => {
    state.agentFollowupTimer = null;
    await refreshAgent();
  }, 1200);
}

function renderAgent(): void {
  const btn = $("agent-btn") as HTMLButtonElement;
  const modelEl = $("agent-chip-model");
  const effortEl = $("agent-chip-effort");
  const fill = $("agent-chip-fill") as HTMLElement;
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
    pctEl.textContent = agent.context && agent.context.max > 0 ? "—" : "";
  } else {
    fill.style.width = `${pct}%`;
    pctEl.textContent = `${pct}%`;
  }
  if (isContextDanger(agent.context)) btn.classList.add("danger");
  else if (isContextWarning(agent.context)) btn.classList.add("warning");
  if (agent.compacting) btn.classList.add("compacting");
  const ctx = agent.context;
  const contextTitle = ctx && ctx.max > 0
    ? ctx.available
      ? `${ctx.used.toLocaleString()} / ${ctx.max.toLocaleString()} tokens (${pct ?? 0}%)`
      : `${ctx.max.toLocaleString()} token context; usage unavailable`
    : "No context data";
  btn.title = `${agentModelName(agent)}${effort ? ` · ${effort}` : ""} · ${contextTitle}`;
  if (!agentPanel.hidden) renderAgentPanel();
}

function renderAgentPanel(): void {
  if (agentPanel.hidden) return;
  const agent = state.agent;
  agentPanel.innerHTML = "";
  const header = el("div", "agent-panel-header");
  header.appendChild(el("span", "agent-panel-title", "Agent context"));
  const close = el("button", "icon-btn small", "✕");
  close.type = "button";
  close.title = "Close";
  close.setAttribute("aria-label", "Close agent context");
  close.onclick = () => setAgentPanelOpen(false);
  header.appendChild(close);
  agentPanel.appendChild(header);

  if (!agent) {
    agentPanel.appendChild(el("div", "agent-panel-note", "Loading agent state…"));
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
    const groups = new Map<string, HTMLOptGroupElement>();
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
      value.textContent = `— / ${fmtTokens(ctx.max)}`;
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
  const metaParts: string[] = [];
  if (ctx?.available) {
    if (ctx.compactionTrigger) metaParts.push(`Compaction at ${fmtTokens(ctx.compactionTrigger)}`);
    if (ctx.compactionCount > 0) metaParts.push(`${ctx.compactionCount} compaction${ctx.compactionCount === 1 ? "" : "s"}`);
  } else if (ctx && ctx.max > 0) {
    metaParts.push("Usage unavailable");
  }
  if (agent.compacting) metaParts.push("Compacting…");
  if (metaParts.length > 0) {
    const meta = el("div", "agent-context-meta", metaParts.join(" · "));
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
  compactBtn.textContent = agent.compacting ? "Compacting…" : "Compact session";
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
      "Summarizes the conversation to free context. Replying in an older comment thread automatically re-sends that thread's history.",
    ),
  );
  positionAgentPanel();
}

function positionAgentPanel(): void {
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

function setAgentPanelOpen(open: boolean): void {
  agentPanel.hidden = !open;
  const btn = $("agent-btn");
  btn.setAttribute("aria-expanded", String(open));
  btn.classList.toggle("active", open);
  if (open) {
    renderAgentPanel();
    positionAgentPanel();
  }
}

async function changeAgentModel(sel: ModelSelection): Promise<void> {
  if (agentControlBusy) return;
  agentControlBusy = true;
  renderAgent();
  try {
    const view = await state.api.setAgentModel(sel);
    state.agent = view;
    const name = agentModelName(view);
    toast(`Agent model set to ${name}${view.current?.variant ? ` · ${view.current.variant}` : ""}`);
  } catch (e) {
    toast(`Could not change model: ${errorMessage(e)}`);
    try {
      state.agent = await state.api.getAgent();
    } catch {
      // Keep the previous state.
    }
  } finally {
    agentControlBusy = false;
    renderAgent();
    scheduleAgentFollowup();
  }
}

async function compactSessionAction(): Promise<void> {
  const agent = state.agent;
  if (!agent || !agent.canCompact || agentControlBusy) return;
  agentControlBusy = true;
  renderAgent();
  try {
    const view = await state.api.compactSession();
    state.agent = view;
    toast("Compacting session…");
  } catch (e) {
    toast(`Compaction failed: ${errorMessage(e)}`);
    try {
      state.agent = await state.api.getAgent();
    } catch {
      // Keep the previous state.
    }
  } finally {
    agentControlBusy = false;
    renderAgent();
    scheduleAgentFollowup();
  }
}

// --- Event listeners ---

function setupListeners(): void {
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
    applyRailWidth(railWidth);
  });
  $("rail-toggle").onclick = () => setRailCollapsed(!state.railCollapsed);
  $("rail-close").onclick = () => setRailCollapsed(true);
  resizer.addEventListener("pointerdown", (ev) => {
    const pe = ev as PointerEvent;
    if (pe.button !== 0) return;
    ev.preventDefault();
    try {
      resizer.setPointerCapture(pe.pointerId);
    } catch {
      // Synthetic pointer events in tests have no active pointer to capture.
    }
    rail.classList.add("resizing");
    const right = rail.getBoundingClientRect().right;
    const move = (e: PointerEvent) => {
      const { min, max } = railBounds();
      railWidth = Math.min(max, Math.max(min, right - e.clientX));
      applyRailWidth(railWidth, true);
    };
    const up = (e: PointerEvent) => {
      resizer.removeEventListener("pointermove", move);
      resizer.removeEventListener("pointerup", up);
      resizer.removeEventListener("pointercancel", up);
      rail.classList.remove("resizing");
      try {
        if (resizer.hasPointerCapture(e.pointerId)) resizer.releasePointerCapture(e.pointerId);
      } catch {
        // Ignore synthetic events without pointer capture.
      }
    };
    resizer.addEventListener("pointermove", move);
    resizer.addEventListener("pointerup", up);
    resizer.addEventListener("pointercancel", up);
  });
  resizer.addEventListener("keydown", (ev) => {
    const ke = ev as KeyboardEvent;
    if (ke.key !== "ArrowLeft" && ke.key !== "ArrowRight") return;
    ke.preventDefault();
    const { min, max } = railBounds();
    const current = Math.min(max, Math.max(min, railWidth));
    railWidth = Math.min(max, Math.max(min, current + (ke.key === "ArrowLeft" ? 16 : -16)));
    applyRailWidth(railWidth, true);
  });
  $("tab-comments").onclick = () => setRailTab("comments");
  $("tab-chat").onclick = () => setRailTab("chat");
  ($("session-select") as HTMLSelectElement).onchange = (ev) => {
    const sel = ev.target as HTMLSelectElement;
    void activateSessionAction(sel.value);
  };
  $("clear-session-btn").onclick = () => void clearSessionAction();
  $("chat-form").onsubmit = (ev) => {
    ev.preventDefault();
    void sendChatMessage();
  };
  $("chat-input").addEventListener("keydown", (ev) => {
    const ke = ev as KeyboardEvent;
    if (ke.key === "Enter" && !ke.shiftKey && !ke.isComposing) {
      ev.preventDefault();
      void sendChatMessage();
    }
  });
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

  const scheduleSelectionCheck = () => {
    if (selectionCheckTimer !== null) window.clearTimeout(selectionCheckTimer);
    selectionCheckTimer = window.setTimeout(() => {
      selectionCheckTimer = null;
      handleSelection();
    }, 0);
  };
  article.addEventListener("mouseup", scheduleSelectionCheck);
  article.addEventListener("keyup", scheduleSelectionCheck);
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
      (t) => t.status === "open" && !t.anchor.unanchored && src >= t.anchor.start && src <= t.anchor.end,
    );
    if (hit) {
      setActiveThread(hit.id);
      return;
    }
    const draft = draftAtSource(src);
    if (draft) {
      if (selectionCheckTimer !== null) {
        window.clearTimeout(selectionCheckTimer);
        selectionCheckTimer = null;
      }
      setActiveThread(null);
      state.reattachThreadId = null;
      const ranges = sourceRangeToDomRanges(article, state.doc.map, draft.start, draft.end);
      const rect = ranges.length ? ranges[0].getBoundingClientRect() : range.getBoundingClientRect();
      showCommentForm({ start: draft.start, end: draft.end }, state.session.id, rect);
      return;
    }
    setActiveThread(null);
  });

  document.addEventListener("mousedown", (ev) => {
    const target = ev.target as Node;
    if (!popover.hidden && !popover.contains(target) && !article.contains(target)) {
      // Clicking elsewhere dismisses the popover but keeps lastSelection for reply attach.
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
