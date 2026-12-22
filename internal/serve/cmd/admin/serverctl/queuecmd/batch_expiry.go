package queuecmd

// What a person does about a durable batch nobody finished: `batch show`
// names a handed-off root nobody has taken, and `batch stop --remove` deletes
// a finished one.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/batch/resume"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/spf13/cobra"
)

// batchShowHandoff is an unclaimed handoff, in Unix seconds. Maintenance may
// expire the root once ExpiresAfter has passed.
type batchShowHandoff struct {
	Since        int64 `json:"since"`
	ExpiresAfter int64 `json:"expires_after"`
}

// batchShowHandoffOf is nil unless the unfinished root is handed off and
// nobody has taken it: its nodes still read as running.
func batchShowHandoffOf(ctx context.Context, conn *sql.DB, identity session.BatchCLIIdentity) (*batchShowHandoff, error) {
	if jobbatch.State(identity.State).Terminal() {
		return nil, nil
	}
	adoption, err := resume.GetAdoption(ctx, conn, identity.Root)
	if errors.Is(err, resume.ErrUnknownAdoption) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("batch show: handoff of %s: %w", identity.Root, err)
	}
	if adoption.State != resume.AdoptionClaimed || adoption.ClaimHostID != resume.PortableOwner {
		return nil, nil
	}
	return &batchShowHandoff{
		Since:        adoption.UpdatedAt,
		ExpiresAfter: adoption.UpdatedAt + int64(session.AsyncDataRetentionAge/time.Second),
	}, nil
}

type batchRemoveResult struct {
	State          string   `json:"state"`
	RootID         string   `json:"root_id"`
	RootState      string   `json:"root_state"`
	OwnerSessionID string   `json:"owner_session_id"`
	Nodes          int64    `json:"nodes"`
	Questions      int64    `json:"questions"`
	UnusedAnswers  []string `json:"unused_answers,omitempty"`
}

func batchRemove(cmd *cobra.Command, store *session.BatchStore, identity session.BatchCLIIdentity, probe session.BatchHostProbe) error {
	removed, err := store.BatchRemoveFinishedRoot(cmd.Context(), identity.Owner, identity.Root, probe)
	if err != nil {
		return err
	}
	result := batchRemoveResult{
		State: "removed", RootID: identity.Root, RootState: removed.State, OwnerSessionID: identity.Owner,
		Nodes: removed.Nodes, Questions: removed.Questions, UnusedAnswers: removed.UnusedAnswers,
	}
	if j, _ := cmd.Flags().GetBool("json"); j {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "removed batch %s (%s): %d nodes, %d questions, %d unused answers; session %s is kept\n",
		result.RootID, result.RootState, result.Nodes, result.Questions, len(result.UnusedAnswers), result.OwnerSessionID); err != nil {
		return err
	}
	for _, node := range result.UnusedAnswers {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "removed unused answer: node=%s\n", node); err != nil {
			return err
		}
	}
	return nil
}
