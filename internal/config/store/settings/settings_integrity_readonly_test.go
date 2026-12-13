package settings

// Tests for CheckModelsIntegrityReadOnly: the raw-config models-integrity
// gate the read-only session observer uses instead of a full config.Load.

import (
	"os"
	"path/filepath"
	"testing"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/stretchr/testify/require"
)

func TestCheckModelsIntegrityReadOnly(t *testing.T) {
	tmp := t.TempDir()
	global := filepath.Join(tmp, "rush.json")

	// Models block without a cache_rev in a LOCKED document (sync_rev
	// present): a mismatch, the exact "locked, missing key" abort the CLI
	// regression exercises.
	require.NoError(t, os.WriteFile(global,
		[]byte(`{"providers":{"zai":{"api_key":"k"}},"sync_rev":"`+HashPassword("pw")+`","models":{"smart":{"provider":"zai","model":"m"}}}`), 0o600))
	err := CheckModelsIntegrityReadOnly(global, "", tmp)
	require.ErrorIs(t, err, cfgmodel.ErrModelsEditedDirectly)

	// No models block: clean, regardless of the lock fact.
	require.NoError(t, os.WriteFile(global,
		[]byte(`{"providers":{"zai":{"api_key":"k"}}}`), 0o600))
	require.NoError(t, CheckModelsIntegrityReadOnly(global, "", tmp))

	// Absent global document and no other source: legacy-clean.
	require.NoError(t, os.Remove(global))
	require.NoError(t, CheckModelsIntegrityReadOnly(global, "", tmp))
}

func TestCheckProcessPasswordReadOnly(t *testing.T) {
	tmp := t.TempDir()
	global := filepath.Join(tmp, "rush.json")

	// A locked document: sync_rev present (plus a stamped models block so
	// this is a legitimate locked store, not a tampered one).
	stamped, err := cfgmodel.ApplyModelsIntegrity(
		`{"providers":{"zai":{"api_key":"k"}},"sync_rev":"` + HashPassword("pw") + `","models":{"smart":{"provider":"zai","model":"m"}}}`)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(global, []byte(stamped), 0o600))

	require.ErrorIs(t, CheckProcessPasswordReadOnly("wrong", global, "", tmp), ErrWrongPassword,
		"a wrong password must be refused read-only")
	require.NoError(t, CheckProcessPasswordReadOnly("pw", global, "", tmp),
		"the correct password must pass read-only")
	require.NoError(t, CheckProcessPasswordReadOnly("", global, "", tmp),
		"no password passes: the writer path's rule is unchanged")

	// A locked workspace-LOCAL document: the same refusal via the local
	// slot (no global lock).
	local := filepath.Join(tmp, "ws", ".rush", "rush.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(local), 0o755))
	localStamped, err := cfgmodel.ApplyModelsIntegrity(
		`{"providers":{"zai":{"api_key":"k"}},"sync_rev":"` + HashPassword("localpw") + `","models":{"smart":{"provider":"zai","model":"m"}}}`)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(local, []byte(localStamped), 0o600))
	require.ErrorIs(t, CheckProcessPasswordReadOnly("nope", "", local, filepath.Join(tmp, "ws")), ErrWrongPassword,
		"a wrong password against a workspace-local lock must be refused")
	require.NoError(t, CheckProcessPasswordReadOnly("localpw", "", local, filepath.Join(tmp, "ws")))
}
