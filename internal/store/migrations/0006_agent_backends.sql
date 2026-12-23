ALTER TABLE sessions ADD COLUMN agent TEXT NOT NULL DEFAULT 'opencode';
ALTER TABLE sessions ADD COLUMN agent_session_created_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions RENAME COLUMN opencode_session_id TO agent_session_id;
ALTER TABLE queue_items RENAME COLUMN opencode_message_id TO agent_message_id;
ALTER TABLE queue_items ADD COLUMN agent_prompt TEXT NOT NULL DEFAULT '';
