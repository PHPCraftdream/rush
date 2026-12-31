package diag

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Breaking line: ps lists both real provider queues and ignores stale records in text and JSON; the text never shortens the names.
func TestPsRendersProviderWaitersForMultipleProviders(t *testing.T) {
	_, dataDir := psIsolateEnv(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dataDir, "provider-slots"), 0o755))
	providers := []string{"ps-alpha-long-provider-name", "ps-beta-long-provider-name"}
	releases := make([]func(), 0, len(providers))
	for _, provider := range providers {
		release, err := machinelock.AcquireRequestSlot(context.Background(), dataDir, provider, 1, nil, nil)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	deadDir := filepath.Join(dataDir, "provider-slots", "stale-provider", "waiters")
	require.NoError(t, os.MkdirAll(deadDir, 0o755))
	deadPath := filepath.Join(deadDir, "stale.json")
	require.NoError(t, os.WriteFile(deadPath, []byte(`{"pid":99999999,"command":"ps-dead","start_key":"stale"}`), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan string, len(providers))
	done := make(chan error, len(providers))
	for _, provider := range providers {
		provider := provider
		go func() {
			_, acquireErr := machinelock.AcquireRequestSlot(ctx, dataDir, provider, 1, func() {
				waiting <- provider
			}, nil)
			done <- acquireErr
		}()
	}
	for range providers {
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("provider contention callback missing")
		}
	}
	pid := os.Getpid()
	text, err := runPsCmd(t)
	require.NoError(t, err)
	assert.Contains(t, text, fmt.Sprintf("PROVIDER WAITS: %d=ps-alpha-long-provider-name,ps-beta-long-provider-name", pid))
	assert.NotContains(t, text, "ps-dead")

	out, err := runPsCmd(t, "--json")
	require.NoError(t, err)
	var doc struct {
		ProviderWaits map[string][]string `json:"provider_waits"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.Equal(t, []string{"ps-alpha-long-provider-name", "ps-beta-long-provider-name"}, doc.ProviderWaits[fmt.Sprint(pid)])
	assert.NotContains(t, out, "ps-dead")
	_, err = os.Stat(deadPath)
	assert.NoError(t, err, "ps must not remove stale waiter records")

	cancel()
	for range providers {
		select {
		case acquireErr := <-done:
			assert.ErrorIs(t, acquireErr, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("provider waiter did not stop after cancellation")
		}
	}
}
