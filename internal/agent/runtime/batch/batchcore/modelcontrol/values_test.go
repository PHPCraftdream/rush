package modelcontrol

import (
	"encoding/json"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
	"github.com/stretchr/testify/require"
)

// Fails if the model build drops inputs or outputs, or if the rows an attach
// compares stop matching what the submit stores (the retry is then refused, or
// a changed value attaches to the old root).
func TestModelValuesBuildAndAttachRows(t *testing.T) {
	p, c, gate := "p", "c", "needs.p.outputs.kind == inputs.wanted"
	outputs := `{"kind":{"type":"string","source":"resource_type"}}`
	raw := Spec{Mode: "parallel", Inputs: json.RawMessage(`{"wanted":"skill"}`), Items: []Item{
		{Tool: "view", ID: &p, Outputs: json.RawMessage(outputs), Input: json.RawMessage(`{}`)},
		{Tool: "view", ID: &c, Needs: []string{"p"}, If: &gate, Input: json.RawMessage(`{}`)},
	}}
	spec, err := BuildSpec(raw, 1, SpecDeps{
		HasRegistry: true, MaxDepth: 8, MaxNodes: 256,
		Measure: func(s []jobbatch.Spec) (int, int, error) { return 1, len(s), nil },
		BuildLeaf: func(it Item, _ string, _ int) (*jobbatch.TaskSpec, error) {
			return &jobbatch.TaskSpec{Kind: "generic", Payload: it.Input}, nil
		},
	})
	require.NoError(t, err)
	canonical := `{"kind":{"source":"resource_type","type":"string"}}`
	require.Equal(t, `{"wanted":"skill"}`, spec.Batch.Inputs)
	require.Equal(t, canonical, spec.Batch.Items[0].Task.Outputs)

	// The engine accepts the built tree and records the same declarations.
	engine, err := jobbatch.NewEngine(jobbatch.Limits{MaxConcurrent: 1, MaxDepth: 8, MaxNodes: 16})
	require.NoError(t, err)
	tr, err := engine.Apply(jobbatch.Event{Type: jobbatch.EventSubmit, Root: "r", Spec: spec})
	require.NoError(t, err)
	require.Len(t, tr.Logic.Definitions, 3)

	rows := requestedSubmitLogicDefs("r", raw)
	require.Len(t, rows, 3)
	stored := map[string][2]string{}
	for _, row := range rows {
		stored[row.NodeID] = [2]string{row.Outputs, row.Inputs}
	}
	for _, record := range tr.Logic.Definitions {
		require.Equal(t, [2]string{record.Outputs, record.Inputs}, stored[string(record.Node)], record.Node)
	}
}

// Fails if the raw gate keeps refusing inputs or outputs, or stops checking
// their placement and null.
func TestModelValuesRawGate(t *testing.T) {
	call := func(spec string) error { return CheckModelCallLogic("batch_run", `{"spec":`+spec+`}`) }
	require.NoError(t, call(`{"mode":"parallel","inputs":{"a":1},"items":[{"id":"p","tool":"view","input":{},"outputs":{}}]}`))
	for spec, code := range map[string]string{
		`{"mode":"parallel","inputs":null,"items":[]}`:                            "invalid_null",
		`{"mode":"parallel","items":[{"tool":"view","inputs":{"a":1}}]}`:          "invalid_placement",
		`{"mode":"parallel","items":[{"batch":{"mode":"parallel","inputs":{}}}]}`: "invalid_placement",
		`{"mode":"parallel","outputs":{},"items":[]}`:                             "invalid_placement",
		`{"mode":"parallel","items":[{"tool":"view","outputs":[]}]}`:              "invalid_type",
		`{"mode":"parallel","items":[{"tool":"view","Outputs":{}}]}`:              "wrong_case_field",
	} {
		var d *logic.Diagnostic
		require.ErrorAs(t, call(spec), &d, spec)
		require.Equal(t, code, d.Code, spec)
	}
}
