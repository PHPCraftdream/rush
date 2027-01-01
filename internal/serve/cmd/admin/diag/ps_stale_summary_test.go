package diag

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/sys/procinfo"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	"github.com/stretchr/testify/require"
)

func TestPsPIDReuseStaleSummaryKeepsHistory(t *testing.T) {
	// Breaking line: count every Alive entry in heartbeat.Summarize; PID reuse adds stale owners to LIVE.
	if procinfo.StartToken(os.Getpid()) == "" {
		t.Skip("process start tokens unavailable")
	}
	hbDir, _ := psIsolateEnv(t)
	const sessionID = "ps-t-pid-reuse-summary"
	ctx := psCtx(sessionID, "", heartbeat.PurposeTurn)
	heartbeat.RecordRequest(ctx, "prov", "m-pidreuse", nil)
	heartbeat.AddUsage(ctx, "prov", "m-pidreuse", heartbeat.Usage{Input: 1000, Output: 250, CostUSD: 0.01})
	heartbeat.FlushForTest()

	var snapshot string
	files, err := os.ReadDir(hbDir)
	require.NoError(t, err)
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(hbDir, file.Name())
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		var entry heartbeat.Entry
		require.NoError(t, json.Unmarshal(data, &entry))
		if entry.Session == sessionID {
			snapshot = path
			break
		}
	}
	require.NotEmpty(t, snapshot, "the writer must publish the seeded row synchronously")
	psRewriteEntry(t, snapshot, func(doc map[string]any) { doc["proc_start"] = "not-the-current-start-token" })

	text, err := runPsCmd(t, "--all", "--model", "m-pidreuse")
	require.NoError(t, err)
	require.Contains(t, text, "stale")
	var textSummary []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "prov/m-pidreuse") {
			textSummary = strings.Fields(line)
			break
		}
	}
	require.NotEmpty(t, textSummary, "text summary row must be present")
	require.GreaterOrEqual(t, len(textSummary), 7, "text summary must include the expected history columns")
	require.Equal(t, []string{"prov/m-pidreuse", "0", "1", "0", "0"}, textSummary[:5])
	require.Equal(t, "$0.0100", textSummary[6], "stale history must retain its cost")

	output, err := runPsCmd(t, "--all", "--json", "--model", "m-pidreuse")
	require.NoError(t, err)
	var doc struct {
		Entries []struct {
			State string `json:"state"`
		} `json:"entries"`
		Summary []struct {
			Model    string  `json:"model"`
			Live     int     `json:"live"`
			Entries  int     `json:"entries"`
			Requests int64   `json:"requests"`
			Input    int64   `json:"input"`
			Output   int64   `json:"output"`
			CostUSD  float64 `json:"cost_usd"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &doc))
	require.Len(t, doc.Entries, 1)
	require.Equal(t, "stale", doc.Entries[0].State)
	require.Len(t, doc.Summary, 1)
	require.Equal(t, "prov/m-pidreuse", doc.Summary[0].Model)
	require.Zero(t, doc.Summary[0].Live)
	require.Equal(t, 1, doc.Summary[0].Entries)
	require.Equal(t, int64(1), doc.Summary[0].Requests)
	require.Equal(t, int64(1000), doc.Summary[0].Input)
	require.Equal(t, int64(250), doc.Summary[0].Output)
	require.InDelta(t, 0.01, doc.Summary[0].CostUSD, 1e-9)
}
