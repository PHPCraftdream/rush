package queueplan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

// Collected counts the blobs one Collect sweep removed.
type Collected struct {
	ExpiredStaged    int64 // staged rows past the expiry cutoff
	RemovedCommitted int64 // committed rows whose item was removed and is unreferenced
}

// StageBlob stores one attachment's decoded bytes as a staged blob row and
// returns the descriptor for payload_json. Deduped per session on sha256:
// an existing staged or committed row with the same sha256 is reused
// (sec.4.2). Enforces the staged-byte budget (sec.4.1). A deleted session
// answers the typed not-found refusal (sec.4.5).
func (s *Store) StageBlob(ctx context.Context, h *sql.DB, sessionID string, att Attachment) (AttachmentDescriptor, error) {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return AttachmentDescriptor{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)

	if err := checkSession(ctx, q, sessionID); err != nil {
		return AttachmentDescriptor{}, err
	}

	desc, err := s.stageBlobInTx(ctx, q, sessionID, att)
	if err != nil {
		return AttachmentDescriptor{}, err
	}
	if err := tx.Commit(); err != nil {
		return AttachmentDescriptor{}, fmt.Errorf("commit: %w", err)
	}
	return desc, nil
}

// stageBlobInTx stages one attachment inside the caller's write
// transaction (sec.4.2). It leaves the row staged; the caller commits it
// to the item with CommitWebQueueBlob afterwards.
func (s *Store) stageBlobInTx(ctx context.Context, q *db.Queries, sessionID string, att Attachment) (AttachmentDescriptor, error) {
	if att.Data == nil {
		// Staged-ref path: the bytes were uploaded earlier; the row must
		// exist (any state).
		blob, err := q.GetWebQueueBlob(ctx, db.GetWebQueueBlobParams{
			SessionID: sessionID,
			Sha256:    att.SHA256,
		})
		if err != nil {
			if isNoRows(err) {
				return AttachmentDescriptor{}, refuse(RefusalInvalid, ReasonBlobNotStaged, "", 0)
			}
			return AttachmentDescriptor{}, err
		}
		return AttachmentDescriptor{
			FileName: att.FileName,
			MimeType: att.MimeType,
			SHA256:   blob.Sha256,
			Size:     blob.DeclaredSize,
		}, nil
	}

	// Inline path: verify the caller's sha against the bytes (sec.3.1).
	sum := sha256.Sum256(att.Data)
	sha := hex.EncodeToString(sum[:])
	if att.SHA256 != "" && att.SHA256 != sha {
		return AttachmentDescriptor{}, refuse(RefusalInvalid, ReasonBlobSHAMismatch, "", 0)
	}

	// Dedupe first: any row (staged or committed) with the same sha256 is
	// reused, and a dedupe hit adds no bytes, so the budget check below is
	// deliberately skipped (sec.4.2).
	row, err := q.GetWebQueueBlob(ctx, db.GetWebQueueBlobParams{
		SessionID: sessionID,
		Sha256:    sha,
	})
	if err == nil {
		return AttachmentDescriptor{
			FileName: att.FileName,
			MimeType: att.MimeType,
			SHA256:   row.Sha256,
			Size:     row.DeclaredSize,
		}, nil
	}
	if !isNoRows(err) {
		return AttachmentDescriptor{}, err
	}

	// Staged-byte budget over the session (sec.4.1).
	staged, err := q.CountWebQueueStagedBytes(ctx, sessionID)
	if err != nil {
		return AttachmentDescriptor{}, err
	}
	if staged+int64(len(att.Data)) > s.quota.StagingBytes {
		return AttachmentDescriptor{}, refuse(RefusalQuota, ReasonStagingBudget, "", 0)
	}

	_, err = q.InsertWebQueueBlob(ctx, db.InsertWebQueueBlobParams{
		ID:           mintBlobID(s.clock()),
		SessionID:    sessionID,
		Sha256:       sha,
		Bytes:        att.Data,
		DeclaredSize: int64(len(att.Data)),
	})
	if err != nil {
		if !isNoRows(err) {
			return AttachmentDescriptor{}, err
		}
		// Another writer inserted the same sha between our read and the
		// insert -- impossible under serialized writes, handled
		// defensively by settling on the existing row.
		row, err := q.GetWebQueueBlob(ctx, db.GetWebQueueBlobParams{
			SessionID: sessionID,
			Sha256:    sha,
		})
		if err != nil {
			return AttachmentDescriptor{}, fmt.Errorf("blob dedupe re-read: %w", err)
		}
		return AttachmentDescriptor{
			FileName: att.FileName,
			MimeType: att.MimeType,
			SHA256:   row.Sha256,
			Size:     row.DeclaredSize,
		}, nil
	}

	return AttachmentDescriptor{
		FileName: att.FileName,
		MimeType: att.MimeType,
		SHA256:   sha,
		Size:     int64(len(att.Data)),
	}, nil
}

// mintBlobID builds one blob id: "wqb" + 13 fixed-width unix-millisecond
// digits + "-" + 8 lowercase hex chars of randomness. Ids of one format
// sort lexicographically by staging time because the millisecond field is
// fixed-width, so the staged-expiry sweep is a plain string compare with
// no extra column; committed rows keep their staged id.
func mintBlobID(now time.Time) string {
	suffix, err := hexOf()
	if err != nil {
		// Unreachable in practice (crypto/rand failure); fall back to a
		// deterministic suffix rather than failing staging.
		suffix = "00000000"
	}
	return "wqb" + fmt.Sprintf("%013d", now.UnixMilli()) + "-" + suffix
}

// hexOf returns 8 lowercase hex chars of crypto/rand entropy.
func hexOf() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// mintBlobIDCutoff returns the earliest still-live blob id prefix: a
// full-length id truncated after the millisecond field, so ids minted in
// the same millisecond as the cutoff sort after it and are kept --
// conservative by less than one millisecond.
func mintBlobIDCutoff(t time.Time) string {
	return "wqb" + fmt.Sprintf("%013d", t.UnixMilli())
}

// Collect sweeps one session: staged rows past the blob expiry, and
// committed rows whose owning item was removed (canceled). Never touches
// a committed blob any surviving item references: every state except
// canceled protects its blob (a done row is its own retained receipt,
// sec.4.2). A deleted session answers the typed not-found refusal
// (sec.4.5).
func (s *Store) Collect(ctx context.Context, h *sql.DB, sessionID string) (Collected, error) {
	tx, err := h.BeginTx(ctx, nil)
	if err != nil {
		return Collected{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	q := db.New(tx)

	if err := checkSession(ctx, q, sessionID); err != nil {
		return Collected{}, err
	}

	// The cutoff is a plain string compare against the time embedded in
	// the blob id (the schema is frozen; see mintBlobID).
	cutoff := mintBlobIDCutoff(s.clock().Add(-s.quota.StagedBlobExpiry))
	expired, err := q.DeleteExpiredStagedWebQueueBlobs(ctx, db.DeleteExpiredStagedWebQueueBlobsParams{
		SessionID:    sessionID,
		ExpiryCutoff: cutoff,
	})
	if err != nil {
		return Collected{}, err
	}
	// Reference-aware sweep of committed blobs whose item is gone.
	removed, err := q.CollectWebQueueBlobsOfRemovedItems(ctx, sessionID)
	if err != nil {
		return Collected{}, err
	}
	if err := tx.Commit(); err != nil {
		return Collected{}, fmt.Errorf("commit: %w", err)
	}
	return Collected{ExpiredStaged: expired, RemovedCommitted: removed}, nil
}
