package db

// batch_park_tx.go is the PARK-lane hand-written transaction helper for the
// batch_park_images event ledger (joint plan #263, resume design section 2).
// It owns the ONLY SQL used for that table, executes everything on the
// CALLER's transaction (never its own writer, never a nested writer), and
// accepts detached value rows — never engine trees, never borrowed maps.
// Every statement is fixed text executed through the same raw path as the
// generated layer, so the PdaBatch prepared-statement cache covers it once
// registered (registration happens at package init; see
// pda_batch_prepare.go).
//
// Layer rule: this file imports nothing from internal/session; callers pass
// plain strings/ints and the detached row structs below. The charged/
// quiesced derivation state machine is a pure function over the ordered
// delta kinds; the CALLER validates the derived image against the engine's
// durable image contract before inserting (this package only enforces the
// schema CHECKs).

import (
	"context"
	"database/sql"
	"fmt"
)

// BatchParkDeltaRow is one ordered park delta input as carried by the engine
// transition: identifiers and the phase value only. Kind is the accepted
// park event kind; Token is the delta's own admission token (which may
// differ from the question's publishing token for consume/settled rows).
// QuestionToken is supplied by the caller's phase-machine derivation (the
// token that published the question addressed by this delta). Phase is the
// caller-derived emission-time phase value.
type BatchParkDeltaRow struct {
	NodeID        string
	Token         int64
	Seq           int64
	Kind          string
	Phase         string
	QuestionToken int64
}

// BatchParkImageState is the derived attempt-image snapshot of one park
// delta (or the latest committed state of one node).
type BatchParkImageState struct {
	Phase         string
	QuestionToken int64
	Charged       bool
	Quiesced      bool
}

// BatchParkImageRow is one ledger row: the delta identity plus its image
// snapshot and the committing projection sequence.
type BatchParkImageRow struct {
	NodeID             string
	Token              int64
	Seq                int64
	Kind               string
	State              BatchParkImageState
	ProjectionSequence int64
}

const (
	batchParkInsertSQL = `INSERT OR IGNORE INTO batch_park_images
    (root_id, node_id, owner_session_id, logical_token, question_seq, kind,
     phase, question_token, charged, quiesced, projection_sequence,
     created_at)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	batchParkGetSQL = `SELECT phase, question_token, charged, quiesced
    FROM batch_park_images
    WHERE root_id = ? AND node_id = ? AND logical_token = ? AND question_seq = ? AND kind = ?`
	batchParkLatestSQL = `SELECT phase, question_token, charged, quiesced, logical_token, question_seq
    FROM batch_park_images
    WHERE root_id = ? AND node_id = ?
    ORDER BY projection_sequence DESC, rowid DESC LIMIT 1`
	batchParkReadSQL = `SELECT node_id, logical_token, question_seq, kind, phase,
     question_token, charged, quiesced, projection_sequence
    FROM batch_park_images
    WHERE root_id = ? AND owner_session_id = ?
    ORDER BY projection_sequence, rowid`
)

func init() {
	for _, query := range []string{
		batchParkInsertSQL, batchParkGetSQL, batchParkLatestSQL, batchParkReadSQL,
	} {
		PdbBatchRegisterSQL(query)
	}
}

// InsertBatchParkImagesTx appends one root's derived park ledger rows on the
// caller's transaction. An identity already present is classified against
// the committed winner: the EXACT same image snapshot is a verified no-op
// (idempotent replay), any differing snapshot is a hard error that aborts
// the whole commit — ON CONFLICT DO NOTHING never silently drops a
// mismatching duplicate.
func (q *Queries) InsertBatchParkImagesTx(ctx context.Context, owner, root string, createdAt int64, rows []BatchParkImageRow) error {
	for i := range rows {
		r := &rows[i]
		res, err := q.PdbBatchRawExec(ctx, batchParkInsertSQL,
			root, r.NodeID, owner, r.Token, r.Seq, r.Kind,
			r.State.Phase, r.State.QuestionToken, boolInt(r.State.Charged), boolInt(r.State.Quiesced),
			r.ProjectionSequence, createdAt)
		if err != nil {
			return fmt.Errorf("batch park: %s/%s/%s: %w", r.NodeID, r.Kind, r.State.Phase, err)
		}
		affected, aerr := res.RowsAffected()
		if aerr != nil {
			return fmt.Errorf("batch park: replay check %s/%s: %w", r.NodeID, r.Kind, aerr)
		}
		if affected == 0 {
			// Lost the identity race (or replaying a committed delta):
			// classify the winner before accepting the replay.
			var phase string
			var qt, charged, quiesced int64
			scan := func() error {
				return q.PdbBatchRawQueryRow(ctx, batchParkGetSQL,
					root, r.NodeID, r.Token, r.Seq, r.Kind).
					Scan(&phase, &qt, &charged, &quiesced)
			}
			if err := scan(); err != nil {
				return fmt.Errorf("batch park: classify %s/%s: %w", r.NodeID, r.Kind, err)
			}
			if phase != r.State.Phase || qt != r.State.QuestionToken ||
				charged != boolInt(r.State.Charged) || quiesced != boolInt(r.State.Quiesced) {
				return fmt.Errorf("batch park: conflicting replay %s/%s/%s: committed (%s,%d,%d,%d) != delta (%s,%d,%d,%d)",
					r.NodeID, r.Kind, r.State.Phase, phase, qt, charged, quiesced,
					r.State.Phase, r.State.QuestionToken, boolInt(r.State.Charged), boolInt(r.State.Quiesced))
			}
		}
	}
	return nil
}

// GetBatchParkImageTx reads one committed delta's image snapshot by its full
// delta identity on the caller's transaction. found=false means no row with
// that identity exists yet.
func (q *Queries) GetBatchParkImageTx(ctx context.Context, root string, delta BatchParkDeltaRow) (BatchParkImageState, bool, error) {
	var s BatchParkImageState
	var charged, quiesced int64
	err := q.PdbBatchRawQueryRow(ctx, batchParkGetSQL,
		root, delta.NodeID, delta.Token, delta.Seq, delta.Kind).
		Scan(&s.Phase, &s.QuestionToken, &charged, &quiesced)
	if err != nil {
		if err == sql.ErrNoRows {
			return BatchParkImageState{}, false, nil
		}
		return BatchParkImageState{}, false, err
	}
	s.Charged, s.Quiesced = charged == 1, quiesced == 1
	return s, true, nil
}

// LatestBatchParkImageTx reads one node's latest committed park image, with
// its delta identity (token and sequence), on the caller's transaction. A
// missing row (no park history yet) returns the zero image with token/seq 0.
func (q *Queries) LatestBatchParkImageTx(ctx context.Context, root, node string) (BatchParkImageState, int64, int64, error) {
	var s BatchParkImageState
	var charged, quiesced int64
	var token, seq int64
	err := q.PdbBatchRawQueryRow(ctx, batchParkLatestSQL, root, node).
		Scan(&s.Phase, &s.QuestionToken, &charged, &quiesced, &token, &seq)
	if err != nil {
		if err == sql.ErrNoRows {
			return BatchParkImageState{}, 0, 0, nil
		}
		return BatchParkImageState{}, 0, 0, err
	}
	s.Charged, s.Quiesced = charged == 1, quiesced == 1
	return s, token, seq, nil
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// ReadBatchParkImages reads one root's full park ledger (ascending
// projection sequence, then insertion order) on the caller's read handle.
func (q *Queries) ReadBatchParkImages(ctx context.Context, owner, root string) ([]BatchParkImageRow, error) {
	rows, err := q.PdbBatchRawQuery(ctx, batchParkReadSQL, root, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BatchParkImageRow{}
	for rows.Next() {
		var r BatchParkImageRow
		var charged, quiesced int64
		if err := rows.Scan(&r.NodeID, &r.Token, &r.Seq, &r.Kind, &r.State.Phase,
			&r.State.QuestionToken, &charged, &quiesced, &r.ProjectionSequence); err != nil {
			return nil, err
		}
		r.State.Charged, r.State.Quiesced = charged == 1, quiesced == 1
		out = append(out, r)
	}
	return out, rows.Err()
}
