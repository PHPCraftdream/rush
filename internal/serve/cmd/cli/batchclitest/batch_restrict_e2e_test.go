package clibatchtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// permissions.run.restrict limits the agent leaf of `batch run`, before and
// after a resume, and leaves the operator's own command leaf alone.
func TestBatchRunRestrictLimitsAgentLeavesOnly(t *testing.T) {
	c := newDurableCLI(t, map[string][]durableTurn{
		"STEP-RUN":    {writeTurn("run.txt"), sayTurn("run done")},
		"STEP-RESUME": {askTurn("Which port?"), writeTurn("resume.txt"), sayTurn("resume done")},
	})
	path := filepath.Join(c.project, "rush.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var cfg map[string]any
	require.NoError(t, json.Unmarshal(raw, &cfg))
	cfg["permissions"] = map[string]any{"run": map[string]any{
		"restrict": true, "allow_tools": []string{"view", "ask_question"},
	}}
	raw, err = json.Marshal(cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o600))

	spec := filepath.Join(c.project, "run.json")
	require.NoError(t, os.WriteFile(spec, []byte(`{"mode":"sequential","items":[`+
		`{"tool":"run_command","input":{"program":"go","args":["env","GOOS"]}},`+
		`{"tool":"agent","input":{"prompt":"STEP-RUN: do your part"}}]}`), 0o600))
	_, stdout, stderr := c.run(t, "", "batch", "run", "-f", spec, "--json")
	var result struct {
		Leaves []struct {
			State string `json:"state"`
		} `json:"leaves"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &result), "stdout: %s\nstderr: %s", stdout, stderr)
	require.Len(t, result.Leaves, 2)
	require.Equal(t, "completed", result.Leaves[0].State, "the operator's command is not restricted")
	require.NotEmpty(t, c.provider.seen("STEP-RUN"), "the agent leaf must have run")
	require.NoFileExists(t, filepath.Join(c.project, "run.txt"))

	first := c.paused(t, []string{"Which port?"}, c.submit(t, "parallel", "STEP-RESUME")...)[0]
	c.answer(t, first, "8080")
	_, stdout, stderr = c.run(t, "", "batch", "resume", first.root)
	require.GreaterOrEqual(t, len(c.provider.seen("STEP-RESUME")), 2,
		"the agent must have continued\nstdout: %s\nstderr: %s", stdout, stderr)
	require.NoFileExists(t, filepath.Join(c.project, "resume.txt"))
}
