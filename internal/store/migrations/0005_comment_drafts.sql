CREATE TABLE comment_drafts (
	session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	start_offset INTEGER NOT NULL,
	end_offset INTEGER NOT NULL,
	text TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	CHECK (start_offset >= 0 AND end_offset > start_offset),
	PRIMARY KEY (session_id, start_offset, end_offset)
);
