-- +goose Up
CREATE TABLE IF NOT EXISTS chunks (
	rowid      INTEGER PRIMARY KEY,
	session_id TEXT NOT NULL,
	ordinal    INTEGER NOT NULL,
	text       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS chunks_by_session ON chunks(session_id);
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_vectors USING vec0(
	embedding float[256] distance_metric=cosine
);
CREATE TABLE IF NOT EXISTS chunk_terms (
	term   INTEGER NOT NULL,
	chunk  INTEGER NOT NULL,
	weight REAL NOT NULL,
	PRIMARY KEY(term, chunk)
) WITHOUT ROWID;
