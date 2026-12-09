package park

import "fmt"

// Image is the durable attempt image of one parked logical attempt: the
// detached value a store projection persists in the same ordered commit as
// the transition's phase delta, and the only thing adoption restores. It
// carries identifiers, NOT secrets: no credentials, no provider objects,
// no tool registry, no raw history.
type Image struct {
	RootID        string
	NodeID        string
	Token         uint64 // Physical admission token of the last charge.
	QuestionToken uint64 // Admission token that published the current question.
	Seq           uint64 // Last published question sequence; 0 = no ask yet.
	Phase         Phase
	Charged       bool
	Quiesced      bool
	// Cursor is the monotone step/history cursor of the attempt
	// (>= 0). Adoption resumes strictly after it; it never moves back.
	Cursor int64
}

// ImageOf freezes the current attempt value into a detached image.
func ImageOf(a Attempt, rootID, nodeID string) Image {
	return Image{RootID: rootID, NodeID: nodeID, Token: a.Token, QuestionToken: a.QuestionToken, Seq: a.Seq, Phase: a.Phase, Charged: a.Charged, Quiesced: a.Quiesced}
}

// Attempt recovers the phase value from an image.
func (i Image) Attempt() Attempt {
	return Attempt{Token: i.Token, QuestionToken: i.QuestionToken, Seq: i.Seq, Phase: i.Phase, Charged: i.Charged, Quiesced: i.Quiesced}
}

// ValidateImage enforces every durable invariant before an image may be
// persisted or restored: exact address, positive bounded identity for any
// published attempt, valid phase, non-negative cursor, and charge/
// quiescence consistency. Quiesced is CURRENT, never historical: quiesced
// implies uncharged; W implies charged and unquiesced (publish needs a
// charge, Y has not run); A is either charged/unquiesced (pre-Y) or
// uncharged/quiesced (post-Y); R implies charged and unquiesced (C re-
// charged here, so an R image is never uncharged); dispositions may still
// carry the unit as an L9 containment hold while physical activity is
// unconfirmed, and hold none once the exit is confirmed (charged XOR
// quiesced, as everywhere). W and R each accept BOTH reachable halves:
// charged (unit still held pre-Y / running continuation) and settled
// post-Y (confirmed park completion or confirmed continuation exit
// returned the unit while the question/continuation receipt persists).
// Only genuinely unreachable combinations are rejected.
func ValidateImage(i Image) error {
	if i.RootID == "" || i.NodeID == "" || len(i.RootID) > 512 || len(i.NodeID) > 512 {
		return fmt.Errorf("park: image address: %w", ErrEdge)
	}
	if !i.Phase.valid() {
		return fmt.Errorf("park: image phase %q: %w", i.Phase, ErrEdge)
	}
	if i.Cursor < 0 {
		return fmt.Errorf("park: image cursor: %w", ErrEdge)
	}
	if i.Phase == PhaseNone {
		if i.Token != 0 || i.QuestionToken != 0 || i.Seq != 0 || i.Charged || i.Quiesced {
			return fmt.Errorf("park: unpublished image carries identity: %w", ErrEdge)
		}
		return nil
	}
	if i.Token == 0 || i.QuestionToken == 0 || i.Seq <= 0 || i.QuestionToken > i.Token {
		return fmt.Errorf("park: image identity: %w", ErrEdge)
	}
	if i.Quiesced && i.Charged {
		return fmt.Errorf("park: image charged and quiesced: %w", ErrEdge)
	}
	chargedLive := i.Charged && !i.Quiesced
	settleLive := !i.Charged && i.Quiesced
	switch i.Phase {
	case PhaseWaiting:
		// Pre-Y the driver still holds the unit; post-Y the park barrier
		// released it while the ask is still waiting for an answer.
		if !chargedLive && !settleLive {
			return fmt.Errorf("park: waiting image incoherent: %w", ErrEdge)
		}
	case PhaseAnswered:
		// Pre-Y the driver still holds the unit; post-Y the park barrier
		// released it. Neither half-state is contradictory.
		if !chargedLive && !settleLive {
			return fmt.Errorf("park: answered image incoherent: %w", ErrEdge)
		}
	case PhaseResumed:
		// Running continuation (charged) or settled continuation whose
		// confirmed exit returned the unit while the R receipt persists.
		if !chargedLive && !settleLive {
			return fmt.Errorf("park: resumed image incoherent: %w", ErrEdge)
		}
	case PhaseExpired, PhaseCancelled:
		// L9: a disposition may still hold the unit while a driver/claim
		// is unconfirmed (containment hold); the charged/quiesced
		// exclusivity checked above is the only additional constraint.
		// Both facts false is contradictory: a disposition is either the
		// charged containment hold or the confirmed quiesced release.
		if !i.Charged && !i.Quiesced {
			return fmt.Errorf("park: disposition image neither charged nor quiesced: %w", ErrEdge)
		}
	}
	return nil
}

// RestoreCursor advances an image's step cursor for adoption. The cursor is
// monotone per attempt: an equal or lower cursor is refused, never silently
// replayed, so a restored driver can only continue after the committed
// point. The image is validated before and after the move.
func RestoreCursor(i Image, cursor int64) (Image, error) {
	if err := ValidateImage(i); err != nil {
		return Image{}, err
	}
	if cursor < 0 || cursor <= i.Cursor {
		return Image{}, fmt.Errorf("park: cursor %d not above %d: %w", cursor, i.Cursor, ErrEdge)
	}
	i.Cursor = cursor
	if err := ValidateImage(i); err != nil {
		return Image{}, err
	}
	return i, nil
}
