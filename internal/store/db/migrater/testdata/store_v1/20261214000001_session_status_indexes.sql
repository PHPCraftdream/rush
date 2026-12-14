-- +goose Up
-- Session-status worker evidence (design docs/plans/2026-12-12-session-status-design.md
-- section "Evidence and timing") pages one worker's messages newest-first by
-- (session_id, max(created_at, updated_at), rowid) with a row cap. The existing
-- idx_messages_session_id_created_at can seek the worker but cannot order by
-- the update clock, so every candidate row is copied into a temporary B-tree
-- and sorted. The expression index keeps the per-worker seek and the freshness
-- order on one index; SQLite appends rowid to the index key, so it breaks ties
-- implicitly.
CREATE INDEX idx_messages_session_freshness
ON messages (session_id, max(created_at, updated_at));

-- The same reader needs the newest assistant row of a worker, including a
-- finished one. idx_messages_unfinished_assistant is partial on
-- finished_at IS NULL, and the general (session_id, created_at) index carries
-- every role and must filter them out. This partial index holds assistant rows
-- only, already in seek order, so the newest-assistant lookup is an index
-- range seek with no sort.
CREATE INDEX idx_messages_session_assistant_created
ON messages (session_id, created_at)
WHERE role = 'assistant';

-- +goose Down
DROP INDEX IF EXISTS idx_messages_session_assistant_created;
DROP INDEX IF EXISTS idx_messages_session_freshness;
