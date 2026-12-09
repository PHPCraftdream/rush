// Package park is the PARK lane's pure phase value component (joint plan
// #263 row 14, R-E): the question-phase vocabulary W/A/R plus the X/K
// dispositions of one parked logical attempt, the exact L-table transition
// machine over that phase, and the durable attempt-image validation used by
// adoption and the ordered commit projection. It is value-only: no *Engine,
// no live handles, no clock, no I/O, and no imports beyond the standard
// library. The engine (internal/session/jobbatch) drives it; this package
// never imports the engine back.
package park

import "errors"

// Phase is the question phase of one logical attempt (resume design 1:
// base lifecycle x question phase, never a new base state). W/A/R are
// phases of the SAME attempt; Expired and Cancelled are question
// dispositions, and the item's base terminal state is decided by the cause,
// not by the phase.
type Phase string

const (
	PhaseNone      Phase = ""                   // No ask published yet.
	PhaseWaiting   Phase = "waiting_for_answer" // W: ask published, not accepted.
	PhaseAnswered  Phase = "answered"           // A: bytes committed, not consumed.
	PhaseResumed   Phase = "resumed"            // R: consumed, continuation charged.
	PhaseExpired   Phase = "expired"            // X disposition.
	PhaseCancelled Phase = "cancelled"          // K disposition.
)

// Disposition reports whether p is a terminal question disposition
// (expired/cancelled). A dispositioned attempt accepts no further input
// (L10): a retry reads its exact retained receipt, it never re-enters.
func (p Phase) Disposition() bool { return p == PhaseExpired || p == PhaseCancelled }

func (p Phase) valid() bool {
	switch p {
	case PhaseNone, PhaseWaiting, PhaseAnswered, PhaseResumed, PhaseExpired, PhaseCancelled:
		return true
	}
	return false
}

// Input names one ordered engine input of the park contract.
type Input string

const (
	InputPublish Input = "publish"     // P: ask published at the safe point.
	InputAck     Input = "acknowledge" // Y: confirmed physical quiescence.
	InputAccept  Input = "accept"      // A1: authorized answer bytes committed.
	InputConsume Input = "consume"     // C: exact child result + receipt committed.
	InputExpire  Input = "expire"      // Question deadline elapsed unanswered wait.
	InputCancel  Input = "cancel"      // Stop before C (or after C, of the continuation).
)

// Effect is the capacity side effect the ENGINE must perform for an
// accepted transition. EffectReleaseUnit is the exactly-once unit return
// and is reported by Y (InputAck) ONLY: no other edge — not A1, not a
// settle disposition, not C — ever releases the execution unit (capacity
// choice: only confirmed Y returns it; L9 holds it while a driver/claim
// is unconfirmed). EffectReacquire reports that the continuation unit was
// re-armed at C: the engine must have WON the ordinary capacity gate
// before applying the edge, and the value is already charged when the
// effect is returned.
type Effect string

const (
	EffectNone        Effect = ""
	EffectReleaseUnit Effect = "release_unit"
	EffectReacquire   Effect = "reacquire_unit"
)

// ErrEdge reports a transition the L-table does not allow: a stale or
// duplicate input (L10), a publish without a charge, a consume before
// confirmed quiescence, or a second question while one is unresolved.
var ErrEdge = errors.New("park: transition not allowed")

// Attempt is the phase value of one logical attempt. Token is the physical
// admission token of the last charge (0 before first charge). QuestionToken
// is set by P and retained through A1/C; a later P replaces it with the
// continuation token. Seq is the last question sequence (0 = no ask yet),
// unsigned because the engine allocates it as Event.Seq uint64.
type Attempt struct {
	Token         uint64
	QuestionToken uint64 // Token that published the current question; retained through Y/A/C.
	Seq           uint64
	Phase         Phase
	Charged       bool // Holds an execution unit (starting/running/cancelling).
	Quiesced      bool // Confirmed park completion: unit returned exactly once.
}

// Charge arms a fresh admission charge of the attempt. A second charge
// without an intervening release is refused (the engine's ordinary
// admission never double-charges; this pins the invariant).
func Charge(a Attempt, token uint64) (Attempt, error) {
	if a.Charged || token == 0 {
		return a, ErrEdge
	}
	a.Token, a.Charged = token, true
	return a, nil
}

// Release returns the unit exactly once at Y. Releasing an uncharged
// attempt is refused: ack never releases twice, and ACK of control or an
// error report alone never releases (L3/L9).
func Release(a Attempt) (Attempt, error) {
	if !a.Charged || a.Quiesced {
		return a, ErrEdge
	}
	a.Charged, a.Quiesced = false, true
	return a, nil
}

// Reacquire re-charges a quiesced attempt at C. Fairness (round-robin
// roots, age within a root) is the engine's admission policy; this only
// pins the value invariant that reacquisition follows quiescence.
func Reacquire(a Attempt, token uint64) (Attempt, error) {
	if a.Charged || !a.Quiesced || token == 0 {
		return a, ErrEdge
	}
	a.Token, a.Charged, a.Quiesced = token, true, false
	return a, nil
}

// Ready reports whether an answered attempt has confirmed quiescence and is
// therefore ready to consume: Y released the unit, so the resume can be
// admitted under the ordinary gates.
func Ready(a Attempt) bool { return a.Phase == PhaseAnswered && a.Quiesced && !a.Charged }

// Transition applies one L-table edge. It never invents a sequence, a
// charge, a settlement or a notice; the engine performs those. The phase
// returned is exact for every allowed edge; a disallowed edge returns the
// input unchanged with ErrEdge.
func Transition(a Attempt, in Input) (Attempt, Effect, error) {
	if a.Phase.Disposition() && !(in == InputAck && a.Charged) {
		return a, EffectNone, ErrEdge // L10: stale/duplicate input, no new attempt; a dispositioned attempt still holding a unit accepts only the containment Y.
	}
	// Charged and Quiesced are mutually exclusive and exhaust the state:
	// a charge arms a unit, Y (or a disposition settle) retires it, C
	// re-arms a new one. Quiesced is CURRENT, never historical: once the
	// continuation is re-charged the park completion no longer holds.
	switch in {
	case InputPublish:
		// P: first ask from a charged fresh attempt, or the next ask from
		// a resumed attempt (L7). The sequence is allocated HERE (+1) so a
		// published phase never exists without a positive sequence: every
		// durable image of a published attempt requires Seq > 0. No second
		// question while one is unresolved (W/A refuse).
		if !(a.Phase == PhaseNone || a.Phase == PhaseResumed) || !a.Charged || a.Quiesced || a.Seq == ^uint64(0) {
			return a, EffectNone, ErrEdge
		}
		a.Seq++
		a.QuestionToken = a.Token
		a.Phase = PhaseWaiting
		return a, EffectNone, nil
	case InputAck:
		// Y: confirmed physical quiescence (no provider, tool, physical
		// pin or untracked descendant still executing). Orthogonal to an
		// early answer, and the ONLY edge that returns the unit: a settle
		// disposition of unconfirmed driver/claim activity (L9) releases
		// through this containment ack, never through the settle itself.
		if !(a.Phase == PhaseWaiting || a.Phase == PhaseAnswered ||
			(a.Phase == PhaseResumed && a.Charged) ||
			(a.Phase.Disposition() && a.Charged)) {
			return a, EffectNone, ErrEdge
		}
		out, err := Release(a)
		if err != nil {
			return a, EffectNone, err
		}
		return out, EffectReleaseUnit, nil
	case InputAccept:
		// A1: bytes committed once; no admission, no charge change. An
		// early answer wins while the old driver is still unwinding.
		if a.Phase != PhaseWaiting {
			return a, EffectNone, ErrEdge
		}
		a.Phase = PhaseAnswered
		return a, EffectNone, nil
	case InputConsume:
		// C: only after confirmed quiescence (Y) and with the engine
		// having already won the ordinary capacity admission gate. The
		// value re-arms the continuation unit HERE (charged, quiescence
		// cleared — quiesced is CURRENT, never historical) and reports
		// EffectReacquire; an image of R therefore always shows a charge.
		if a.Phase != PhaseAnswered || a.Charged || !a.Quiesced {
			return a, EffectNone, ErrEdge
		}
		out, err := Reacquire(a, a.Token)
		if err != nil {
			return a, EffectNone, err
		}
		out.Phase = PhaseResumed
		return out, EffectReacquire, nil
	case InputExpire:
		// Question TTL elapsed: ONLY an unanswered wait expires (L8). A
		// (accepted bytes) is NOT question-TTL-expirable: an accepted answer
		// is disposed by the item's hard deadline or a stop, which the
		// engine routes through InputCancel with its own cause. The
		// disposition is recorded, but ONLY Y returns the execution unit:
		// a charge held by unconfirmed driver/claim activity stays held
		// (L9) until the containment ack confirms the exit.
		if a.Phase != PhaseWaiting {
			return a, EffectNone, ErrEdge
		}
		a.Phase = PhaseExpired
		return a, EffectNone, nil
	case InputCancel:
		// Stop before C cancels the question; stop after C cancels the
		// running continuation (L8). Same rule as expiry: the phase only
		// records K. Cause latching and settlement are the engine's
		// first-cause-wins rules, and disposition/cause settlement must
		// NOT release unconfirmed physical activity (L9): any held unit
		// is returned by the containment ack, never here.
		a.Phase = PhaseCancelled
		return a, EffectNone, nil
	default:
		return a, EffectNone, ErrEdge
	}
}
