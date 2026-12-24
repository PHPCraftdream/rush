-- +goose Up
-- Copies of tree data for listings: believed only while no writer marks the tree.
CREATE TABLE IF NOT EXISTS tree_summaries (
  tree_id TEXT PRIMARY KEY,
  format INTEGER NOT NULL,
  work INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS session_summaries (
  session_id TEXT PRIMARY KEY,
  tree_id TEXT NOT NULL,
  workspace_root TEXT NOT NULL,
  updated_at INTEGER NOT NULL,
  active_at INTEGER NOT NULL,
  spent REAL NOT NULL,
  "row" BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_session_summaries_tree ON session_summaries (tree_id);
CREATE TABLE IF NOT EXISTS tree_dirty (
  tree_id TEXT NOT NULL,
  writer_id TEXT NOT NULL,
  PRIMARY KEY (tree_id, writer_id)
);

-- +goose Down
DROP TABLE IF EXISTS tree_dirty;
DROP TABLE IF EXISTS session_summaries;
DROP TABLE IF EXISTS tree_summaries;
