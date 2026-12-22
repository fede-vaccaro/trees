CREATE TABLE sessions_new (
	id TEXT PRIMARY KEY,
	document_path TEXT NOT NULL,
	primary_root TEXT NOT NULL,
	opencode_session_id TEXT NOT NULL DEFAULT '',
	archived_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
INSERT INTO sessions_new(id, document_path, primary_root, opencode_session_id, archived_at, created_at, updated_at)
SELECT id, document_path, primary_root, opencode_session_id, 0, created_at, updated_at FROM sessions;
DROP TABLE sessions;
ALTER TABLE sessions_new RENAME TO sessions;
CREATE UNIQUE INDEX idx_sessions_active_document ON sessions(document_path) WHERE archived_at = 0;
CREATE INDEX idx_sessions_document ON sessions(document_path, created_at);
