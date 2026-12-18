CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	document_path TEXT NOT NULL UNIQUE,
	primary_root TEXT NOT NULL,
	opencode_session_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE repos (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	path TEXT NOT NULL,
	alias TEXT NOT NULL,
	PRIMARY KEY (session_id, alias)
);

CREATE TABLE revisions (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	parent_id TEXT NOT NULL DEFAULT '',
	content_hash TEXT NOT NULL,
	source TEXT NOT NULL CHECK (source IN ('external', 'agent')),
	producing_queue_item_id TEXT NOT NULL DEFAULT '',
	restored_from_id TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX idx_revisions_session ON revisions(session_id, created_at);

CREATE TABLE threads (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	status TEXT NOT NULL DEFAULT 'open',
	anchor_json TEXT NOT NULL,
	last_resolved_revision TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX idx_threads_session ON threads(session_id);

CREATE TABLE queue_items (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	comment TEXT NOT NULL,
	state TEXT NOT NULL CHECK (state IN ('queued', 'resolving', 'running', 'done', 'needs_attention', 'failed')),
	base_revision_id TEXT NOT NULL DEFAULT '',
	result_revision_id TEXT NOT NULL DEFAULT '',
	opencode_message_id TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	attention_json TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	started_at INTEGER NOT NULL DEFAULT 0,
	completed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_queue_session ON queue_items(session_id, created_at);
CREATE UNIQUE INDEX idx_queue_one_active ON queue_items(session_id) WHERE state IN ('resolving', 'running');

CREATE TABLE messages (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
	author TEXT NOT NULL CHECK (author IN ('user', 'agent')),
	body TEXT NOT NULL,
	queue_item_id TEXT NOT NULL DEFAULT '',
	revision_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX idx_messages_thread ON messages(thread_id, created_at);
