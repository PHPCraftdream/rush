package queueplan

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db"
)

func marshalPayload(p Payload) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal queue payload: %w", err)
	}
	return string(b), nil
}

func unmarshalPayload(s string) (Payload, error) {
	var p Payload
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return Payload{}, fmt.Errorf("unmarshal queue payload: %w", err)
	}
	return p, nil
}

// digestOp hashes the canonical request fields: kind then fields in
// fixed order, each length-prefixed (sec.3.1: stable field order; envelope
// fields are excluded).
func digestOp(kind OpKind, fields ...string) string {
	h := sha256.New()
	var buf [binary.MaxVarintLen64]byte
	put := func(s string) {
		n := binary.PutUvarint(buf[:], uint64(len(s)))
		h.Write(buf[:n])
		h.Write([]byte(s))
	}
	put(digestDomain)
	put(string(kind))
	for _, f := range fields {
		put(f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

const digestDomain = "webqueue-digest-v1"

// verifyAttachments computes the verified sha256 (inline bytes override
// and are checked against a caller-provided sha) plus sizes for Admit.
func verifyAttachments(atts []Attachment) ([]Attachment, error) {
	out := make([]Attachment, len(atts))
	copy(out, atts)
	for i := range out {
		if out[i].Data == nil {
			if out[i].SHA256 == "" {
				return nil, errors.New("empty attachment sha256")
			}
			continue
		}
		sum := sha256.Sum256(out[i].Data)
		computed := hex.EncodeToString(sum[:])
		if out[i].SHA256 != "" && out[i].SHA256 != computed {
			return nil, refuse(RefusalInvalid, ReasonBlobSHAMismatch, "", 0)
		}
		out[i].SHA256 = computed
	}
	return out, nil
}

// attachmentDigestFields appends the canonical digest fields of one
// attachment (sec.3.1 fixed order): fileName, mimeType, verified sha256.
func attachmentDigestFields(atts []Attachment) []string {
	fields := make([]string, 0, 3*len(atts))
	for _, a := range atts {
		fields = append(fields, a.FileName, a.MimeType, a.SHA256)
	}
	return fields
}

// itemFromRow converts a generated row to the caller's view.
func itemFromRow(row db.WebQueueItem) (Item, error) {
	payload, err := unmarshalPayload(row.PayloadJson)
	if err != nil {
		return Item{}, fmt.Errorf("queue item %s: %w", row.ID, err)
	}
	item := Item{
		ID:         row.ID,
		SessionID:  row.SessionID,
		ClientOpID: row.ClientOpID,
		Seq:        row.Seq,
		Revision:   row.Revision,
		State:      row.State,
		Payload:    payload,
		OpDigest:   row.OpDigest,
		CreatedAt:  time.Unix(row.CreatedAt, 0).UTC(),
		UpdatedAt:  time.Unix(row.UpdatedAt, 0).UTC(),
	}
	if row.ExecutionID.Valid {
		item.ExecutionID = row.ExecutionID.String
	}
	if row.AttemptFence.Valid {
		item.AttemptFence = row.AttemptFence.Int64
	}
	if row.LastError.Valid {
		item.LastError = row.LastError.String
	}
	if row.ExecutionOutcome.Valid {
		item.ExecutionOutcome = row.ExecutionOutcome.String
	}
	return item, nil
}

func receiptFromRow(row db.WebQueueOp) Receipt {
	return Receipt{
		SessionID:  row.SessionID,
		ClientOpID: row.ClientOpID,
		ItemID:     row.ItemID,
		Outcome:    Outcome(row.Outcome),
		OpDigest:   row.OpDigest,
		SettledAt:  time.Unix(row.SettledAt, 0).UTC(),
	}
}
