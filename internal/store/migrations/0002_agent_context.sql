ALTER TABLE queue_items ADD COLUMN history_included INTEGER NOT NULL DEFAULT 0;

CREATE TABLE session_agent_settings (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
	provider_id TEXT NOT NULL DEFAULT '',
	model_id TEXT NOT NULL DEFAULT '',
	variant TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);
