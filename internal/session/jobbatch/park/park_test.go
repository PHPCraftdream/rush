package park

import (
	"fmt"
	"testing"
)

// chargedWaiting is the canonical post-P value: ask published, unit held.
func chargedWaiting() Attempt {
	a, err := Charge(Attempt{}, 7)
	if err != nil {
		panic("chargedWaiting: charge: " + err.Error())
	}
	var eff Effect
	a, eff, err = Transition(a, InputPublish)
	if err != nil || eff != EffectNone {
		panic(fmt.Sprintf("chargedWaiting: publish: eff=%v err=%v", eff, err))
	}
	a.QuestionToken = a.Token
	return a
}

// TestTransitionEdges walks the full allowed L-table edge set and denies
// every duplicate, premature or stale edge (L10), including a second ask
// while one is unresolved (L4) and repeated ask cycles after a resumed
// attempt (L7).
func TestTransitionEdges(t *testing.T) {
	t.Run("publish_cycles", func(t *testing.T) {
		// P -> Y -> A1 -> Y -> C -> P: a resumed attempt may ask again.
		a, err := Charge(Attempt{}, 1)
		if err != nil {
			t.Fatalf("charge: %v", err)
		}
		a, eff, err := Transition(a, InputPublish)
		if err != nil || eff != EffectNone || a.Phase != PhaseWaiting || !a.Charged || a.Seq != 1 {
			t.Fatalf("P: phase=%s eff=%s err=%v charged=%v seq=%d", a.Phase, eff, err, a.Charged, a.Seq)
		}
		a, eff, err = Transition(a, InputAck)
		if err != nil || eff != EffectReleaseUnit || !a.Quiesced || a.Charged {
			t.Fatalf("Y: quiesced=%v charged=%v eff=%s err=%v", a.Quiesced, a.Charged, eff, err)
		}
		a, eff, err = Transition(a, InputAccept)
		if err != nil || eff != EffectNone || a.Phase != PhaseAnswered {
			t.Fatalf("A1: phase=%s eff=%s err=%v", a.Phase, eff, err)
		}
		a, eff, err = Transition(a, InputConsume)
		if err != nil || eff != EffectReacquire || a.Phase != PhaseResumed || !a.Charged || a.Quiesced {
			t.Fatalf("C: phase=%s eff=%s err=%v charged=%v quiesced=%v", a.Phase, eff, err, a.Charged, a.Quiesced)
		}
		a, eff, err = Transition(a, InputPublish)
		if err != nil || a.Phase != PhaseWaiting || !a.Charged || a.Seq != 2 || a.QuestionToken != a.Token {
			t.Fatalf("next P after R: phase=%s eff=%s err=%v seq=%d", a.Phase, eff, err, a.Seq)
		}
	})

	t.Run("no_second_question", func(t *testing.T) {
		a := chargedWaiting()
		if _, _, err := Transition(a, InputPublish); err != ErrEdge {
			t.Fatalf("P from W: err=%v want ErrEdge", err)
		}
	})

	t.Run("consume_needs_y", func(t *testing.T) {
		a, _ := Charge(Attempt{}, 2)
		a, _, _ = Transition(a, InputPublish)
		a, _, _ = Transition(a, InputAccept)
		if _, _, err := Transition(a, InputConsume); err != ErrEdge {
			t.Fatalf("C before Y: err=%v want ErrEdge", err)
		}
	})

	t.Run("ack_once_and_only_from_w_or_a", func(t *testing.T) {
		a := chargedWaiting()
		a, _, _ = Transition(a, InputAck)
		if _, _, err := Transition(a, InputAck); err != ErrEdge {
			t.Fatalf("double Y: err=%v want ErrEdge", err)
		}
		fresh, _ := Charge(Attempt{}, 3)
		if _, _, err := Transition(fresh, InputAck); err != ErrEdge {
			t.Fatalf("Y before P: err=%v want ErrEdge", err)
		}
	})

	t.Run("accept_only_from_waiting", func(t *testing.T) {
		a, _ := Charge(Attempt{}, 4)
		if _, _, err := Transition(a, InputAccept); err != ErrEdge {
			t.Fatalf("A1 pre-P: err=%v want ErrEdge", err)
		}
	})

	t.Run("dispositions_are_terminal", func(t *testing.T) {
		// L10: after the containment Y releases the held unit, the
		// disposition is fully terminal against every input.
		for _, in := range []Input{InputPublish, InputAck, InputAccept, InputConsume, InputExpire, InputCancel} {
			w := chargedWaiting()
			w, _, _ = Transition(w, InputExpire)
			if !w.Charged {
				t.Fatal("X of a charged attempt dropped the unit; only Y releases (capacity choice/L9)")
			}
			w, eff, err := Transition(w, InputAck)
			if err != nil || eff != EffectReleaseUnit || w.Charged || !w.Quiesced {
				t.Fatalf("containment Y after X: eff=%s err=%v charged=%v quiesced=%v", eff, err, w.Charged, w.Quiesced)
			}
			if _, _, err := Transition(w, in); err != ErrEdge {
				t.Fatalf("input %s after settled X: err=%v want ErrEdge", in, err)
			}
		}
		// K of a charged attempt holds the unit (L9 containment); the phase
		// never re-enters.
		for _, p := range []func() Attempt{chargedWaiting, func() Attempt {
			a, _ := Charge(Attempt{}, 5)
			return a
		}} {
			a := p()
			a, eff, err := Transition(a, InputCancel)
			if err != nil || a.Phase != PhaseCancelled {
				t.Fatalf("K: phase=%s eff=%s err=%v", a.Phase, eff, err)
			}
			if _, _, err := Transition(a, InputPublish); err != ErrEdge {
				t.Fatalf("P after K: err=%v want ErrEdge", err)
			}
		}
	})

	t.Run("only_y_releases_held_unit", func(t *testing.T) {
		// X and K of a charged attempt must NOT release: the value keeps
		// the charge as an L9 containment hold; the confirmed-exit ack Y
		// is the exactly-once release. A disposition of an already-released
		// attempt carries no effect and no second Y.
		w := chargedWaiting()
		w, eff, err := Transition(w, InputExpire)
		if err != nil || eff != EffectNone || !w.Charged {
			t.Fatalf("X charged: eff=%s err=%v charged=%v", eff, err, w.Charged)
		}
		w, eff, err = Transition(w, InputAck)
		if err != nil || eff != EffectReleaseUnit || w.Charged || !w.Quiesced {
			t.Fatalf("containment Y: eff=%s err=%v charged=%v quiesced=%v", eff, err, w.Charged, w.Quiesced)
		}
		k := chargedWaiting()
		k, eff, err = Transition(k, InputCancel)
		if err != nil || eff != EffectNone || !k.Charged {
			t.Fatalf("K charged: eff=%s err=%v charged=%v", eff, err, k.Charged)
		}
		k, eff, err = Transition(k, InputAck)
		if err != nil || eff != EffectReleaseUnit || k.Charged || !k.Quiesced {
			t.Fatalf("containment Y after K: eff=%s err=%v charged=%v quiesced=%v", eff, err, k.Charged, k.Quiesced)
		}
		// Stop of the running continuation (R): same containment rule.
		r := chargedWaiting()
		r, _, _ = Transition(r, InputAck)
		r, _, _ = Transition(r, InputAccept)
		r, _, _ = Transition(r, InputConsume)
		r, eff, err = Transition(r, InputCancel)
		if err != nil || eff != EffectNone || !r.Charged {
			t.Fatalf("K of R: eff=%s err=%v charged=%v", eff, err, r.Charged)
		}
		r, eff, err = Transition(r, InputAck)
		if err != nil || eff != EffectReleaseUnit || r.Charged || !r.Quiesced {
			t.Fatalf("containment Y after K of R: eff=%s err=%v charged=%v quiesced=%v", eff, err, r.Charged, r.Quiesced)
		}
		// A disposition of an already-released attempt (K post-Y): no
		// effect, no charge, and a further Y is refused.
		p := chargedWaiting()
		p, _, _ = Transition(p, InputAck)
		p, _, _ = Transition(p, InputAccept)
		p, eff, err = Transition(p, InputCancel)
		if err != nil || eff != EffectNone || p.Charged {
			t.Fatalf("K post-Y: eff=%s err=%v charged=%v", eff, err, p.Charged)
		}
		if _, _, err := Transition(p, InputAck); err != ErrEdge {
			t.Fatalf("second Y post-release: err=%v want ErrEdge", err)
		}
	})

	t.Run("publish_needs_charge", func(t *testing.T) {
		if _, _, err := Transition(Attempt{}, InputPublish); err != ErrEdge {
			t.Fatalf("P uncharged: err=%v want ErrEdge", err)
		}
	})

	t.Run("rc_e_edges_answered_never_ttl_expires", func(t *testing.T) {
		// REVERT-MUTANT RC-E-Edges first assertion (L8): A is not
		// question-TTL-expirable. Reverting Transition's expire gate to the
		// old W-or-A rule fails this first check.
		a := chargedWaiting()
		a, _, _ = Transition(a, InputAccept)
		if _, _, err := Transition(a, InputExpire); err != ErrEdge {
			t.Fatalf("A TTL expire: err=%v want ErrEdge", err)
		}
		// A's disposal is the item deadline/stop (cancel with the engine's
		// cause), still holding the unit until the containment Y.
		a, eff, err := Transition(a, InputCancel)
		if err != nil || a.Phase != PhaseCancelled || !a.Charged || eff != EffectNone {
			t.Fatalf("A hard-deadline cancel: phase=%s eff=%s charged=%v err=%v", a.Phase, eff, a.Charged, err)
		}
		// W expiry is unchanged and never releases by itself.
		w := chargedWaiting()
		w, eff, err = Transition(w, InputExpire)
		if err != nil || w.Phase != PhaseExpired || !w.Charged || eff != EffectNone {
			t.Fatalf("W TTL expire: phase=%s eff=%s charged=%v err=%v", w.Phase, eff, w.Charged, err)
		}
	})

	t.Run("rc_e_charge_consume_gates", func(t *testing.T) {
		// REVERT-MUTANT RC-E-Charge first assertion: C admits nothing by
		// itself — it requires confirmed quiescence (Y) and re-arms the
		// continuation unit exactly once; reverting the C gate or the
		// Reacquire invariant fails here.
		a := chargedWaiting()
		a, _, _ = Transition(a, InputAccept)
		if _, _, err := Transition(a, InputConsume); err != ErrEdge {
			t.Fatalf("C before Y: err=%v want ErrEdge", err)
		}
		a, _, _ = Transition(a, InputAck)
		out, eff, err := Transition(a, InputConsume)
		if err != nil || eff != EffectReacquire || out.Phase != PhaseResumed || !out.Charged || out.Quiesced || out.Token != a.Token {
			t.Fatalf("C after Y: phase=%s eff=%s charged=%v quiesced=%v token=%d err=%v", out.Phase, eff, out.Charged, out.Quiesced, out.Token, err)
		}
	})

	t.Run("unknown_input", func(t *testing.T) {
		if _, _, err := Transition(chargedWaiting(), Input("bogus")); err != ErrEdge {
			t.Fatalf("bogus: err=%v want ErrEdge", err)
		}
	})

	t.Run("charge_release_reacquire_values", func(t *testing.T) {
		if _, err := Charge(Attempt{}, 0); err != ErrEdge {
			t.Fatalf("zero token: err=%v want ErrEdge", err)
		}
		if _, err := Release(Attempt{}); err != ErrEdge {
			t.Fatalf("release uncharged: err=%v want ErrEdge", err)
		}
		a, _ := Charge(Attempt{}, 9)
		if _, err := Reacquire(a, 9); err != ErrEdge {
			t.Fatalf("reacquire pre-Y: err=%v want ErrEdge", err)
		}
	})
}

// TestValidateImage covers the durable image invariants: address, phase,
// cursor, per-phase charge/quiescence coherence and monotone adoption.
func TestValidateImage(t *testing.T) {
	base := func() Image {
		a := chargedWaiting()
		return ImageOf(a, "root", "node")
	}

	t.Run("valid_phases", func(t *testing.T) {
		if err := ValidateImage(Image{RootID: "root", NodeID: "node"}); err != nil {
			t.Fatalf("unpublished image: %v", err) // PhaseNone, zero identity.
		}
		badNone := Image{RootID: "root", NodeID: "node", Phase: PhaseNone, QuestionToken: 1}
		if err := ValidateImage(badNone); err == nil {
			t.Fatal("unpublished image with Q token accepted")
		}
		if err := ValidateImage(base()); err != nil {
			t.Fatalf("W image: %v", err)
		}
		a := chargedWaiting()
		a, _, _ = Transition(a, InputAccept)
		if err := ValidateImage(ImageOf(a, "root", "node")); err != nil {
			t.Fatalf("A pre-Y image: %v", err)
		}
		a, _, _ = Transition(a, InputAck)
		if err := ValidateImage(ImageOf(a, "root", "node")); err != nil {
			t.Fatalf("A post-Y image: %v", err)
		}
		a, _, _ = Transition(a, InputConsume)
		if a.Phase != PhaseResumed || !a.Charged || a.Quiesced {
			t.Fatalf("C must re-charge the value: charged=%v quiesced=%v", a.Charged, a.Quiesced)
		}
		if err := ValidateImage(ImageOf(a, "root", "node")); err != nil {
			t.Fatalf("R image: %v", err)
		}
		x, _, _ := Transition(chargedWaiting(), InputExpire)
		if err := ValidateImage(ImageOf(x, "root", "node")); err != nil {
			t.Fatalf("X containment image (charged, L9): %v", err)
		}
	})

	t.Run("address_and_identity", func(t *testing.T) {
		bad := base()
		bad.RootID = ""
		if err := ValidateImage(bad); err == nil {
			t.Fatal("empty root accepted")
		}
		noTok := base()
		noTok.Token = 0
		if err := ValidateImage(noTok); err == nil {
			t.Fatal("published image without token accepted")
		}
		noSeq := base()
		noSeq.Seq = 0
		if err := ValidateImage(noSeq); err == nil {
			t.Fatal("published image without sequence accepted")
		}
		unpub := Image{RootID: "root", NodeID: "node", Phase: PhaseNone, Token: 1}
		if err := ValidateImage(unpub); err == nil {
			t.Fatal("unpublished image with identity accepted")
		}
	})

	t.Run("contradictory_charge_quiescence", func(t *testing.T) {
		both := base()
		both.Quiesced = true
		if err := ValidateImage(both); err == nil {
			t.Fatal("charged and quiesced accepted")
		}
		wUncharged := base()
		wUncharged.Charged = false
		wUncharged.Quiesced = true
		// REVERT-MUTANT RC-E-Reduce first assertion: post-Y W (confirmed
		// park completion, question still unanswered) is a REACHABLE image
		// and must be accepted; reverting ValidateImage to the
		// waiting-needs-charge rule fails here.
		if err := ValidateImage(wUncharged); err != nil {
			t.Fatalf("post-Y waiting image rejected: %v", err)
		}
		wNeither := base()
		wNeither.Charged = false
		wNeither.Quiesced = false
		if err := ValidateImage(wNeither); err == nil {
			t.Fatal("waiting neither charged nor quiesced accepted")
		}
		rUncharged := Image{RootID: "root", NodeID: "node", Token: 1, QuestionToken: 1, Seq: 1, Phase: PhaseResumed}
		if err := ValidateImage(rUncharged); err == nil {
			t.Fatal("resumed neither charged nor quiesced accepted")
		}
		rSettled := rUncharged
		rSettled.Quiesced = true
		// REVERT-MUTANT RC-E-Reduce second assertion: a settled R (running
		// continuation stopped, containment Y returned the unit, receipt
		// preserved) is reachable and must be accepted.
		if err := ValidateImage(rSettled); err != nil {
			t.Fatalf("settled resumed image rejected: %v", err)
		}
		// L9 containment hold: a cancelled attempt may still carry the
		// unit while physical activity is unconfirmed; charged AND quiesced
		// is still contradictory (only Y releases, and it clears the charge).
		kCharged := base()
		kCharged.Phase = PhaseCancelled
		if err := ValidateImage(kCharged); err != nil {
			t.Fatalf("cancelled containment hold rejected: %v", err)
		}
		kBoth := kCharged
		kBoth.Quiesced = true
		if err := ValidateImage(kBoth); err == nil {
			t.Fatal("cancelled charged and quiesced accepted")
		}
		// X/K with NEITHER charged nor quiesced is contradictory: a
		// disposition is either the L9 containment hold (charged, unconfirmed
		// driver/claim) or the confirmed quiesced release — both false cannot
		// happen. Either single fact is a valid disposition image.
		for _, phase := range []Phase{PhaseExpired, PhaseCancelled} {
			neither := Image{RootID: "root", NodeID: "node", Token: 1, QuestionToken: 1, Seq: 1, Phase: phase}
			if err := ValidateImage(neither); err == nil {
				t.Fatalf("%s image neither charged nor quiesced accepted", phase)
			}
			hold := neither
			hold.Charged = true
			if err := ValidateImage(hold); err != nil {
				t.Fatalf("%s containment hold rejected: %v", phase, err)
			}
			released := neither
			released.Quiesced = true
			if err := ValidateImage(released); err != nil {
				t.Fatalf("%s quiesced release rejected: %v", phase, err)
			}
		}
	})

	t.Run("negative_cursor", func(t *testing.T) {
		bad := base()
		bad.Cursor = -1
		if err := ValidateImage(bad); err == nil {
			t.Fatal("negative cursor accepted")
		}
	})

	t.Run("restore_cursor_monotone", func(t *testing.T) {
		i := base()
		if _, err := RestoreCursor(i, 0); err == nil {
			t.Fatal("equal cursor accepted")
		}
		if _, err := RestoreCursor(i, -1); err == nil {
			t.Fatal("negative cursor accepted")
		}
		got, err := RestoreCursor(i, 4)
		if err != nil || got.Cursor != 4 {
			t.Fatalf("advance: cursor=%d err=%v", got.Cursor, err)
		}
		if _, err := RestoreCursor(got, 3); err == nil {
			t.Fatal("regress accepted")
		}
	})
}
