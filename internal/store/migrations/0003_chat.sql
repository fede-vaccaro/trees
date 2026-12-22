ALTER TABLE threads ADD COLUMN kind TEXT NOT NULL DEFAULT 'comment';
CREATE UNIQUE INDEX idx_threads_one_chat ON threads(session_id) WHERE kind = 'chat';
