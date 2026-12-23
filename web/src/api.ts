import type { SourceMap } from "./sourceMap";

export interface Session {
  id: string;
  documentPath: string;
  primaryRoot: string;
  agent?: string;
  agentSessionId?: string;
  agentSessionCreatedAt?: string;
  archivedAt?: string;
  createdAt: string;
  updatedAt: string;
}

export interface SessionSummary extends Session {
  active: boolean;
  commentCount: number;
  chatCount: number;
}

export interface Repo {
  path: string;
  alias: string;
}

export interface DocumentView {
  sessionId: string;
  documentPath: string;
  primaryRoot: string;
  revisionId: string;
  contentHash: string;
  html: string;
  map: SourceMap;
  references: Repo[];
}

export interface Anchor {
  start: number;
  end: number;
  quote: string;
  prefix: string;
  suffix: string;
  headingPath?: string[];
  blockIndex: number;
  revision: string;
  unanchored?: boolean;
}

export interface Message {
  id: string;
  threadId: string;
  author: "user" | "agent";
  body: string;
  html?: string;
  queueItemId?: string;
  revisionId?: string;
  createdAt: string;
}

export interface PermissionRequest {
  id: string;
  sessionID: string;
  action: string;
  resources: string[];
  save?: string[];
  message?: string;
}

export interface Attention {
  kind: "anchor" | "permission";
  message?: string;
  permissions?: PermissionRequest[];
}

export interface QueueItem {
  id: string;
  sessionId: string;
  threadId: string;
  comment: string;
  state: "queued" | "resolving" | "running" | "done" | "needs_attention" | "failed";
  baseRevisionId?: string;
  resultRevisionId?: string;
  agentMessageId?: string;
  error?: string;
  attention?: Attention;
  createdAt: string;
  updatedAt: string;
  startedAt?: string;
  completedAt?: string;
}

export interface ThreadView {
  id: string;
  sessionId: string;
  status: "open" | "resolved";
  anchor: Anchor;
  lastResolvedRevision?: string;
  messages: Message[];
  queueItems: QueueItem[];
  createdAt: string;
  updatedAt: string;
}

export interface CommentDraft {
  start: number;
  end: number;
  text: string;
}

export interface Revision {
  id: string;
  sessionId: string;
  parentId?: string;
  contentHash: string;
  source: "external" | "agent";
  producingQueueItemId?: string;
  restoredFromId?: string;
  summary?: string;
  createdAt: string;
}

export interface DiffLine {
  kind: "equal" | "add" | "remove";
  text: string;
}

export interface RevisionDetail {
  revision: Revision;
  parent?: Revision;
  content: string;
  diff: DiffLine[];
}

export interface ModelOption {
  providerId: string;
  modelId: string;
  name: string;
  contextLimit: number;
  outputLimit?: number;
  variants: string[];
}

export interface ModelSelection {
  providerId: string;
  modelId: string;
  variant?: string;
}

export interface AgentContextUsage {
  available: boolean;
  used: number;
  max: number;
  compactionTrigger?: number;
  reserved?: number;
  measured?: number;
  compacted: boolean;
  compactionCount: number;
}

export interface AgentView {
  available: boolean;
  busy: boolean;
  pending: number;
  compacting: boolean;
  canCompact: boolean;
  compactReason?: string;
  compactionError?: string;
  models: ModelOption[];
  current?: ModelSelection;
  context?: AgentContextUsage;
  error?: string;
}

async function request<T>(method: string, url: string, body?: unknown): Promise<T> {
  const res = await fetch(url, {
    method,
    credentials: "same-origin",
    headers: body !== undefined ? { "Content-Type": "application/json" } : undefined,
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await res.text();
  let data: any = null;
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
  return data as T;
}

export class Api {
  constructor(private sessionId: string) {}

  get sessionIdValue(): string {
    return this.sessionId;
  }

  async getSession(): Promise<{ session: Session; references: Repo[] }> {
    return request("GET", "/api/session");
  }

  async getDocument(): Promise<DocumentView> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/document`);
  }

  async getThreads(): Promise<{ threads: ThreadView[] }> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/threads`);
  }

  async getChat(): Promise<ThreadView> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/chat`);
  }

  async getDrafts(): Promise<{ drafts: CommentDraft[] }> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/drafts`);
  }

  async saveDraft(start: number, end: number, text: string): Promise<{ drafts: CommentDraft[] }> {
    return request("PUT", `/api/sessions/${encodeURIComponent(this.sessionId)}/drafts`, { start, end, text });
  }

  async deleteDraft(start: number, end: number): Promise<{ drafts: CommentDraft[] }> {
    return request("DELETE", `/api/sessions/${encodeURIComponent(this.sessionId)}/drafts?start=${start}&end=${end}`);
  }

  async sendChatMessage(message: string): Promise<ThreadView> {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/chat`, { message });
  }

  async getHistory(): Promise<{ sessions: SessionSummary[] }> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/history`);
  }

  async clearSession(): Promise<{ session: Session; references: Repo[] }> {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/clear`, {});
  }

  async activateSession(sessionId: string): Promise<{ session: Session; references: Repo[] }> {
    return request("POST", `/api/sessions/${encodeURIComponent(sessionId)}/activate`, {});
  }

  async createComment(start: number, end: number, comment: string): Promise<ThreadView> {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/threads`, { start, end, comment });
  }

  async reply(threadId: string, comment: string, selection?: { start: number; end: number }): Promise<ThreadView> {
    return request("POST", `/api/threads/${encodeURIComponent(threadId)}/replies`, { comment, selection });
  }

  async reanchor(threadId: string, start: number, end: number): Promise<ThreadView> {
    return request("POST", `/api/threads/${encodeURIComponent(threadId)}/anchor`, { start, end });
  }

  async setThreadStatus(threadId: string, status: "open" | "resolved"): Promise<ThreadView> {
    return request("PATCH", `/api/threads/${encodeURIComponent(threadId)}`, { status });
  }

  async editQueueComment(itemId: string, comment: string): Promise<void> {
    await request("PATCH", `/api/queue-items/${encodeURIComponent(itemId)}`, { comment });
  }

  async retryQueueItem(itemId: string): Promise<void> {
    await request("POST", `/api/queue-items/${encodeURIComponent(itemId)}/retry`);
  }

  async respondPermission(itemId: string, allow: boolean): Promise<void> {
    await request("POST", `/api/queue-items/${encodeURIComponent(itemId)}/permission`, { allow });
  }

  async getRevisions(): Promise<{ revisions: Revision[] }> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions`);
  }

  async getRevision(revId: string): Promise<RevisionDetail> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions/${encodeURIComponent(revId)}`);
  }

  async restoreRevision(revId: string): Promise<{ revision: Revision }> {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/revisions/${encodeURIComponent(revId)}/restore`);
  }

  async getAgent(): Promise<AgentView> {
    return request("GET", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent`);
  }

  async setAgentModel(selection: ModelSelection): Promise<AgentView> {
    return request("PUT", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent/model`, selection);
  }

  async compactSession(): Promise<AgentView> {
    return request("POST", `/api/sessions/${encodeURIComponent(this.sessionId)}/agent/compact`, {});
  }
}
