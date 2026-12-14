package sesskit

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
)

// Bounded reads. Each query asks for limit+1 rows: the extra row is the
// overflow sentinel and is never returned to the caller.
//
// These are the exact query strings the production reader passes to SQLite.
// They are exported so the query-plan tests can EXPLAIN the same constants
// instead of a hand-written copy that can silently drift from production.

// EvidenceHeldRootsQuery seeks one owner's held batch roots through the
// partial live-key index.
const EvidenceHeldRootsQuery = `
	SELECT node_id, tool_call_id, state
	FROM batch_nodes INDEXED BY idx_batch_nodes_live_key
	WHERE owner_session_id = ? AND node_id = root_id
	  AND state IN ('pending', 'starting', 'running', 'cancelling')
	ORDER BY created_at, root_id
	LIMIT ?`

// EvidenceHierarchyQuery seeks one batch node's children through the parent
// index, in task ordinal order.
const EvidenceHierarchyQuery = `
	SELECT node_id, parent_id, kind, state, child_session_id, created_at
	FROM batch_nodes INDEXED BY idx_batch_nodes_parent
	WHERE root_id = ? AND parent_id = ?
	ORDER BY ordinal, node_id
	LIMIT ?`

// EvidenceChildSessionQuery is the bounded primary-key existence read for one
// linked worker child. LIMIT 1 keeps the lookup to at most one returned row.
const EvidenceChildSessionQuery = `
	SELECT id FROM sessions
	WHERE id = ?
	LIMIT 1`

// EvidenceMessagePageQuery is the production per-worker freshness page. The
// windowed cumulative length nulls `parts` as soon as the remaining aggregate
// part-byte budget is exceeded, and the row-number guard nulls the LIMIT+1
// overflow sentinel before the Go scanner can materialize it. The order
// matches the freshness expression index; Go re-sorts by fresh/rid so no outer
// ORDER BY is needed.
const EvidenceMessagePageQuery = `
	SELECT id, role, created_at, updated_at, finished_at,
	       is_summary_message, origin, notice_kind, parts_len, fresh, rid,
	       CASE WHEN rn <= ? AND parts_cum <= ? THEN parts END AS parts
	FROM (
		SELECT id, role, created_at, updated_at, finished_at,
		       is_summary_message, origin, notice_kind,
		       length(CAST(parts AS BLOB)) AS parts_len,
		       sum(length(CAST(parts AS BLOB))) OVER (
		           ORDER BY max(created_at, updated_at) DESC, rowid DESC
		           ROWS UNBOUNDED PRECEDING
		       ) AS parts_cum,
		       row_number() OVER (
		           ORDER BY max(created_at, updated_at) DESC, rowid DESC
		       ) AS rn,
		       max(created_at, updated_at) AS fresh,
		       rowid AS rid,
		       parts
		FROM messages
		WHERE session_id = ?
		ORDER BY max(created_at, updated_at) DESC, rowid DESC
		LIMIT ?
	)`

// EvidenceLatestAssistantMessageQuery is the separate newest-assistant seek.
// It uses assistant creation order, not freshness, so the partial
// idx_messages_session_assistant_created index serves the seek. It also nulls
// an oversized parts value before it reaches Go.
const EvidenceLatestAssistantMessageQuery = `
	SELECT id, role, created_at, updated_at, finished_at,
	       is_summary_message, origin, notice_kind, parts_len, rid,
	       CASE WHEN parts_len <= ? THEN parts END AS parts
	FROM (
		SELECT id, role, created_at, updated_at, finished_at,
		       is_summary_message, origin, notice_kind,
		       length(CAST(parts AS BLOB)) AS parts_len,
		       rowid AS rid,
		       parts
		FROM messages
		WHERE session_id = ? AND role = 'assistant' AND is_summary_message = 0
		ORDER BY created_at DESC, rowid DESC
		LIMIT 1
	)`

// EvidenceLatestAssistantIDQuery is the identity-only form of the same
// assistant creation-order seek.
const EvidenceLatestAssistantIDQuery = `
	SELECT id FROM messages
	WHERE session_id = ? AND role = 'assistant' AND is_summary_message = 0
	ORDER BY created_at DESC, rowid DESC
	LIMIT 1`

func (w *evidenceWalk) readHeldRoots(ctx context.Context, owner string, limit int) ([]batchRootRow, bool, int, error) {
	rows, err := w.tx.QueryContext(ctx, EvidenceHeldRootsQuery, owner, limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	out := make([]batchRootRow, 0, limit)
	overflow := false
	seen := 0
	for rows.Next() {
		seen++
		var row batchRootRow
		var call sql.NullString
		if err := rows.Scan(&row.rootID, &call, &row.state); err != nil {
			return out, overflow, seen, err
		}
		row.toolCallID = call.String
		if len(out) >= limit {
			overflow = true
			continue
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return out, overflow, seen, err
	}
	return out, overflow, seen, nil
}

func (w *evidenceWalk) readHierarchy(ctx context.Context, rootID, parentID string, limit int) ([]hierarchyRow, bool, int, error) {
	rows, err := w.tx.QueryContext(ctx, EvidenceHierarchyQuery, rootID, parentID, limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	out := make([]hierarchyRow, 0, limit)
	overflow := false
	seen := 0
	for rows.Next() {
		seen++
		var row hierarchyRow
		var parentID, childSessionID sql.NullString
		if err := rows.Scan(&row.nodeID, &parentID, &row.kind, &row.state, &childSessionID, &row.createdAt); err != nil {
			return out, overflow, seen, err
		}
		row.parentID = parentID.String
		row.childSessionID = childSessionID.String
		if len(out) >= limit {
			overflow = true
			continue
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return out, overflow, seen, err
	}
	return out, overflow, seen, nil
}

func (w *evidenceWalk) readMessageRows(ctx context.Context, sessionID string, limit int) ([]messageRow, bool, int, error) {
	rows, err := w.tx.QueryContext(ctx, EvidenceMessagePageQuery, limit, w.budget.partBytes, sessionID, limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()
	out := make([]messageRow, 0, limit)
	overflow := false
	seen := 0
	for rows.Next() {
		seen++
		row, err := scanMessageRow(rows.Scan)
		if err != nil {
			return out, overflow, seen, err
		}
		if len(out) >= limit {
			overflow = true
			continue
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return out, overflow, seen, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].sortFresh != out[j].sortFresh {
			return out[i].sortFresh > out[j].sortFresh
		}
		return out[i].sortRowID > out[j].sortRowID
	})
	return out, overflow, seen, nil
}

func (w *evidenceWalk) readLatestAssistant(ctx context.Context, sessionID string) (messageRow, error) {
	rows, err := w.tx.QueryContext(ctx, EvidenceLatestAssistantMessageQuery, w.budget.partBytes, sessionID)
	if err != nil {
		return messageRow{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return messageRow{}, rows.Err()
	}
	return scanLatestAssistantRow(rows.Scan)
}

func scanMessageRow(scan func(...any) error) (messageRow, error) {
	var row messageRow
	var finished sql.NullInt64
	var summary int
	var parts sql.NullString
	if err := scan(&row.id, &row.role, &row.createdAt, &row.updatedAt, &finished,
		&summary, &row.origin, &row.noticeKind, &row.partsLen, &row.sortFresh, &row.sortRowID, &parts); err != nil {
		return messageRow{}, err
	}
	row.finishedAt = finished.Int64
	row.hasFinishedAt = finished.Valid
	row.summary = summary != 0
	row.parts = parts.String
	row.partsLoaded = parts.Valid
	return row, nil
}

func scanLatestAssistantRow(scan func(...any) error) (messageRow, error) {
	var row messageRow
	var finished sql.NullInt64
	var summary int
	var parts sql.NullString
	if err := scan(&row.id, &row.role, &row.createdAt, &row.updatedAt, &finished,
		&summary, &row.origin, &row.noticeKind, &row.partsLen, &row.sortRowID, &parts); err != nil {
		return messageRow{}, err
	}
	row.finishedAt = finished.Int64
	row.hasFinishedAt = finished.Valid
	row.summary = summary != 0
	row.parts = parts.String
	row.partsLoaded = parts.Valid
	return row, nil
}

// partProjection decodes only identity/timing fields. Argument, result and
// reasoning payloads are never materialized into an evidence value.
type partProjection struct {
	Type string `json:"type"`
	Data struct {
		Name       string `json:"name"`
		ID         string `json:"id"`
		ToolCallID string `json:"tool_call_id"`
		Finished   bool   `json:"finished"`
		Partial    bool   `json:"partial"`
		Reason     string `json:"reason"`
		IssuedAt   int64  `json:"issued_at"`
		ResultAt   int64  `json:"result_at"`
		StartedAt  int64  `json:"started_at"`
		FinishedAt int64  `json:"finished_at"`
	} `json:"data"`
}

func projectEvidenceParts(raw string) ([]EvidencePart, bool) {
	var wrappers []partProjection
	if err := json.Unmarshal([]byte(raw), &wrappers); err != nil {
		return nil, false
	}
	parts := make([]EvidencePart, 0, len(wrappers))
	for _, wrapper := range wrappers {
		part := EvidencePart{Kind: wrapper.Type}
		switch wrapper.Type {
		case "tool_call":
			part.ToolName = wrapper.Data.Name
			part.CallID = wrapper.Data.ID
			part.Finished = wrapper.Data.Finished
			part.IssuedAt = wrapper.Data.IssuedAt
		case "tool_result":
			part.ToolName = wrapper.Data.Name
			part.CallID = wrapper.Data.ToolCallID
			part.ResultAt = wrapper.Data.ResultAt
		case "finish":
			part.Partial = wrapper.Data.Partial
			part.FinishReason = wrapper.Data.Reason
		case "reasoning":
			part.ReasoningStartedAt = wrapper.Data.StartedAt
			part.ReasoningFinishedAt = wrapper.Data.FinishedAt
		}
		parts = append(parts, part)
	}
	return parts, true
}

func addEvidenceUnknown(dst *[]string, name string) {
	for _, existing := range *dst {
		if existing == name {
			return
		}
	}
	*dst = append(*dst, name)
}

func hasEvidenceUnknown(names []string, name string) bool {
	for _, existing := range names {
		if existing == name {
			return true
		}
	}
	return false
}

func batchStateTerminal(state string) bool {
	switch state {
	case "completed", "failed", "cancelled", "timed_out", "interrupted", "skipped":
		return true
	}
	return false
}
