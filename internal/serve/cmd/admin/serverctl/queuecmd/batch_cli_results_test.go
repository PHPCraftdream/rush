package queuecmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func TestBatchRunResultIncludesEveryLeafOutcome(t *testing.T) {
	nodes := []db.BatchNode{
		{NodeID: "r", Kind: "batch", State: "failed"},
		{NodeID: "r.1", Kind: "task", State: "completed", OutcomeCode: "ok", OutcomeSummary: "first", ResponseEnvelope: dbString(`{"details":{"data":"alpha"}}`)},
		{NodeID: "r.2", Kind: "task", State: "failed", OutcomeCode: "exit_7", OutcomeSummary: "second", ResponseEnvelope: dbString(`{"details":{"data":"beta"}}`)},
	}
	got := batchLeafResults(nodes, map[string]string{"r.1": "alpha", "r.2": "beta"})
	require.Len(t, got, 2)
	require.Equal(t, "completed", got[0].State)
	require.Equal(t, "ok", got[0].Code)
	require.Equal(t, "first", got[0].Summary)
	require.Equal(t, "alpha", got[0].Output)
	require.True(t, bytes.Contains(got[0].Details, []byte("alpha")))
	require.Equal(t, "failed", got[1].State)
	require.Equal(t, "exit_7", got[1].Code)
	require.Equal(t, "second", got[1].Summary)
	require.Equal(t, "beta", got[1].Output)
	require.True(t, bytes.Contains(got[1].Details, []byte("beta")))
}

func dbString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }

// TestBatchRunLeafResultJSONShape pins the literal JSON bytes of the
// `rush batch run --json` leaf object (G4 LegacyOutputContract): exactly
// node_id, state, code, summary, output, and details only when the stored
// envelope carried one. Both assertions compare exact marshaled bytes
// (field order and omitempty behavior included), not semantic JSON.
func TestBatchRunLeafResultJSONShape(t *testing.T) {
	raw, err := json.Marshal([]batchRunLeafResult{{
		NodeID: "r.1", State: "completed", Code: "ok", Summary: "first", Output: "alpha",
	}})
	require.NoError(t, err)
	require.Equal(t, `[{"node_id":"r.1","state":"completed","code":"ok","summary":"first","output":"alpha"}]`, string(raw))

	withDetails, err := json.Marshal(batchRunLeafResult{
		NodeID: "r.2", State: "failed", Code: "exit_7", Output: "beta", Details: json.RawMessage(`{"data":"beta"}`),
	})
	require.NoError(t, err)
	// Exact bytes in struct field order: summary has no omitempty (renders as
	// ""), details does (omitted entirely in the first assertion).
	require.Equal(t, `{"node_id":"r.2","state":"failed","code":"exit_7","summary":"","output":"beta","details":{"data":"beta"}}`, string(withDetails))
}

// TestBatchLeafResultsRenderMissingOutputAsEmpty pins the rendering behavior
// for an absent output-map entry: the leaf result's Output field is empty.
// Successful empty run_command output is normalized upstream to "no output";
// an absent entry here represents missing/unavailable output, not that case.
func TestBatchLeafResultsRenderMissingOutputAsEmpty(t *testing.T) {
	nodes := []db.BatchNode{
		{NodeID: "r.1", Kind: "task", State: "completed", OutcomeCode: "ok", OutcomeSummary: "ran"},
		{NodeID: "r.2", Kind: "task", State: "skipped", OutcomeSummary: "after failure"},
		{NodeID: "r.3", Kind: "task", State: "completed", OutcomeCode: "ok", OutcomeSummary: "empty"},
	}
	got := batchLeafResults(nodes, nil)
	require.Len(t, got, 3)
	for _, leaf := range got {
		require.Empty(t, leaf.Output, "node %s: missing output renders as the empty string", leaf.NodeID)
	}
	require.Nil(t, got[2].Details, "a completed leaf without a stored envelope renders no details")
}
