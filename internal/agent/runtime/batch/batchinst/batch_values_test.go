package batchinst

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Only the CLI entries take inputs and outputs. Fails if the served or the
// typed entry starts accepting a value declaration.
func TestExternalValuesLocalEntriesOnly(t *testing.T) {
	const outputs = `"outputs":{"kind":{"source":"resource_type","type":"string"}}`
	for _, raw := range []string{
		`{"mode":"parallel","inputs":{"a":1},"items":[{"tool":"view","input":{}}]}`,
		`{"mode":"parallel","items":[{"id":"p","tool":"view","input":{},` + outputs + `}]}`,
	} {
		_, err := ParseBatchExternalSpecJSONWithAgentDepthAndLogic([]byte(raw), 2)
		require.Equal(t, "not_yet_available", logicDiagnostic(t, err).Code, raw)
		_, err = ParseBatchExternalSpecJSONWithLogic([]byte(raw))
		require.NoError(t, err, raw)
	}
	d := logicDiagnostic(t, ValidateTypedLogicRaw([]byte(`{"kind":"controlled",`+outputs+`}`)))
	require.Equal(t, "not_yet_available", d.Code)

	// The second guard of the served entry does not depend on the walker.
	_, err := (BatchExternalSpec{Items: []BatchExternalSpec{{Tool: "view", Outputs: []byte(`{}`)}}}).SpecWithAgentDepth(2)
	require.Equal(t, "not_yet_available", logicDiagnostic(t, err).Code)
}
