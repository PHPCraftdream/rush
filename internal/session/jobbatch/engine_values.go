package jobbatch

import (
	"fmt"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
)

// engine_values.go owns the frozen values of a root: its immutable inputs and
// the typed outputs a successful producer publishes. A value is committed with
// the settlement that publishes it, so no dependant can start ahead of it.

// codeOutputContract fails a successful producer that broke its declaration.
const codeOutputContract = "output_contract"

// nodeValues are the canonical encodings one node holds.
type nodeValues struct {
	inputs  string // Root only.
	outputs string // What a successful producer published; "" is absent.
}

// declareValues accepts the value declarations of one spec node, so a typed
// submit cannot bypass the intake checks.
func (n *treeNode) declareValues(s Spec) error {
	refuse := func(feature string) error {
		return fmt.Errorf("%w: %w", ErrInvalidSpec, &logic.Diagnostic{Code: "invalid_placement", Path: feature, Feature: feature})
	}
	if t := s.Task; t != nil {
		if t.Outputs == "" {
			return nil
		}
		if t.logic == nil || t.logic.Name == "" {
			return refuse("outputs")
		}
		if _, err := logic.OutputSources(t.Outputs); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidSpec, err)
		}
		return nil
	}
	if s.Batch.Inputs == "" {
		return nil
	}
	if n.parent != nil {
		return refuse("inputs")
	}
	if _, err := logic.DecodeInputs(s.Batch.Inputs); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidSpec, err)
	}
	n.inputs = s.Batch.Inputs
	return nil
}

// publish applies n's output contract to an accepted report. The returned
// Facts are the published values: all of them on a real success, none
// otherwise. A broken promise fails the leaf and is never tolerated.
func (n *treeNode) publish(r Result) Result {
	facts := r.Facts
	r.Facts = ""
	if n.task.Outputs == "" || r.State != StateCompleted || n.view.Cause != CauseNone || r.Fault {
		return r
	}
	root := logicRoot(n)
	out, err := logic.PublishOutputs(n.task.Outputs, facts, frozenBytes(root))
	if err != nil {
		r.State, r.Code, r.Fault = StateFailed, codeOutputContract, true
		return r
	}
	n.outputs, r.Facts = out, out
	return r
}

// frozenBytes is what one root already holds against logic.MaxFrozenBytes.
func frozenBytes(n *treeNode) int {
	total := len(n.inputs) + len(n.outputs)
	for _, c := range n.children {
		total += frozenBytes(c)
	}
	return total
}

// publishedOutputs gathers what n's direct needs published. A need that
// published nothing has no entry: its outputs read as null.
func publishedOutputs(n *treeNode) map[string]string {
	var out map[string]string
	for _, need := range n.logic.Needs {
		producer := n.parent.logicNames[need][0] // A family never publishes.
		if producer.outputs == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[need] = producer.outputs
	}
	return out
}

// declarationRecord is the declaration part of one durable definition; n is a
// task leaf or a root with inputs.
func declarationRecord(n *treeNode) LogicDefinitionRecord {
	rec := LogicDefinitionRecord{Root: n.view.Root, Node: n.view.ID, Inputs: n.inputs}
	if t := n.task; t != nil {
		rec.ContinueOnError, rec.ExportsAnswer, rec.Outputs = t.ContinueOnError, t.ExportsAnswer, t.Outputs
	}
	return rec
}

// adoptValues restores one imported node's frozen values. A producer that
// succeeded without its committed values refuses the import: unreadable is
// never treated as absent.
func (t *treeNode) adoptValues(n *AdoptedNode) error {
	if t.task == nil {
		if b := n.Spec.Batch; b.Inputs != "" {
			if _, err := logic.DecodeInputs(b.Inputs); err != nil || n.Parent != "" {
				return fmt.Errorf("%w: inputs at %q", ErrAdoptState, n.ID)
			}
			t.inputs = b.Inputs
		}
		return nil
	}
	promised := t.task.Outputs != "" && n.State == StateCompleted && n.Outcome.State == StateCompleted
	if !promised {
		return nil
	}
	if err := logic.CheckPublished(t.task.Outputs, n.Outputs); err != nil {
		return fmt.Errorf("%w: outputs of %q: %w", ErrAdoptState, n.ID, err)
	}
	t.outputs = n.Outputs
	return nil
}
