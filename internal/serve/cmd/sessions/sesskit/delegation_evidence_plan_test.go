package sesskit

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Query-plan proof for the bounded delegation-evidence reader.
// These tests EXPLAIN the exact exported constants the production reader
// passes to SQLite: the held-root seek, the hierarchy seek, the worker message
// page and both newest-assistant seeks. The driver list is defined in the
// driver-tagged files (delegation_evidence_plan_drivers_*.go) with the same
// build tags the migrater tests use, so every shipped driver is exercised on
// hosts where both build.
//
// Intended production reverts:
//   - removing INDEXED BY idx_batch_nodes_live_key from EvidenceHeldRootsQuery
//     lets SQLite pick a historical owner index and loses the named-index
//     assertion;
//   - changing the hierarchy ORDER BY away from (ordinal, node_id) stops the
//     parent index from supplying the leading order term and loses the
//     index-served last-term-sort assertion;
//   - changing the message page ORDER BY away from
//     max(created_at, updated_at) DESC, rowid DESC loses
//     idx_messages_session_freshness (or introduces a temporary B-tree);
//   - changing either newest-assistant seek to the freshness clock loses
//     idx_messages_session_assistant_created.
func TestReadDelegationEvidence_PlansUseProductionIndexes(t *testing.T) {
	for _, driver := range evidencePlanDrivers {
		t.Run(driver, func(t *testing.T) {
			conn := evidenceDBWithDriver(t, driver)

			held := evidenceQueryPlan(t, conn, EvidenceHeldRootsQuery, "owner", 257)
			// The live-key partial index supplies the owner/root seek. This
			// query's created_at, root_id order is not part of that index, so
			// a small terminal sort is expected; only the index is pinned.
			require.Contains(t, held, "USING INDEX idx_batch_nodes_live_key", "plan:\n%s", held)
			require.NotContains(t, held, "SCAN batch_nodes", "plan:\n%s", held)

			hierarchy := evidenceQueryPlan(t, conn, EvidenceHierarchyQuery, "root", "parent", 65)
			require.Contains(t, hierarchy, "USING INDEX idx_batch_nodes_parent", "plan:\n%s", hierarchy)
			require.NotContains(t, hierarchy, "SCAN batch_nodes", "plan:\n%s", hierarchy)
			// The index supplies (root_id, parent_id, ordinal); the trailing
			// node_id tie-break needs a sort of the last ORDER BY term. This
			// exact detail also proves the leading ordinal term still comes
			// from the index: changing or removing that ordering loses it.
			require.Contains(t, hierarchy, "TEMP B-TREE FOR LAST TERM OF ORDER BY",
				"hierarchy ordering must keep ordinal as the index-served first term; plan:\n%s", hierarchy)

			page := evidenceQueryPlan(t, conn, EvidenceMessagePageQuery,
				512, EvidencePartByteCap, "session", 513)
			requirePlanUses(t, page, "idx_messages_session_freshness", "messages")

			assistantID := evidenceQueryPlan(t, conn, EvidenceLatestAssistantIDQuery, "session")
			requirePlanUses(t, assistantID, "idx_messages_session_assistant_created", "messages")

			assistantRow := evidenceQueryPlan(t, conn, EvidenceLatestAssistantMessageQuery,
				EvidencePartByteCap, "session")
			requirePlanUses(t, assistantRow, "idx_messages_session_assistant_created", "messages")

			existence := evidenceQueryPlan(t, conn, EvidenceChildSessionQuery, "session")
			require.NotContains(t, existence, "SCAN sessions", "plan:\n%s", existence)
		})
	}
}

// TestReadDelegationEvidence_ProductionQueriesChooseNewest checks the answers
// the plans are meant to produce: freshness is max(created_at, updated_at) and
// the newest assistant is creation order. Intended revert: swapping either
// clock in the production constants flips the asserted winners.
func TestReadDelegationEvidence_ProductionQueriesChooseNewest(t *testing.T) {
	conn := evidenceDB(t)
	const sessionID = "plan-session"
	insertSession(t, conn, sessionID)
	for _, row := range []struct {
		id                   string
		role                 string
		createdAt, updatedAt int64
		finished             int64
	}{
		// Oldest row, but edited last: freshness must put it first.
		{"m-updated", "assistant", 100, 900, 901},
		{"m-created", "user", 500, 500, 0},
		// Newest assistant by creation, untouched by a later edit.
		{"m-assistant", "assistant", 700, 700, 701},
		// A non-assistant row newer than every assistant row.
		{"m-newer-user", "user", 800, 800, 0},
	} {
		_, err := conn.ExecContext(t.Context(),
			`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at, finished_at)
			 VALUES (?, ?, ?, '[]', ?, ?, NULLIF(?, 0))`,
			row.id, sessionID, row.role, row.createdAt, row.updatedAt, row.finished)
		require.NoError(t, err)
	}

	rows, err := conn.QueryContext(t.Context(), EvidenceMessagePageQuery,
		512, EvidencePartByteCap, sessionID, 513)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var order []string
	for rows.Next() {
		row, err := scanMessageRow(rows.Scan)
		require.NoError(t, err)
		order = append(order, row.id)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{"m-updated", "m-newer-user", "m-assistant", "m-created"}, order)

	var newest string
	require.NoError(t, conn.QueryRowContext(t.Context(), EvidenceLatestAssistantIDQuery, sessionID).Scan(&newest))
	require.Equal(t, "m-assistant", newest)
}

func evidenceQueryPlan(t *testing.T, conn *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, notUsed any
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "; ")
}

func requirePlanUses(t *testing.T, plan, index, table string) {
	t.Helper()
	require.Contains(t, plan, "USING INDEX "+index, "plan:\n%s", plan)
	require.NotContains(t, plan, "TEMP B-TREE", "plan:\n%s", plan)
	require.NotContains(t, plan, "SCAN "+table, "plan:\n%s", plan)
}
