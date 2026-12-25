package settings

// The load-time models-integrity rule expressed over plain paths, shared by
// the Store methods (the ConfigStore construction path) and the read-only
// standalone check used by observer commands that must never build a
// ConfigStore, load provider catalogs, or configure models.

import (
	"os"
	"path/filepath"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
)

// integrityPaths bundles the three path facts the models-integrity check
// needs: the store's resolved global settings slot, the store's workspace
// settings slot, and the process working directory.
type integrityPaths struct {
	globalDataPath string
	workspacePath  string
	workingDir     string
}

// lockExistsForPaths is AnyLockExists's source list expressed over plain
// paths so the Store method and the standalone check share one rule. A read
// error counts as "lock exists" and fails closed.
func lockExistsForPaths(p integrityPaths) bool {
	sources := []settingsLockSource{
		{path: datadir.GlobalConfigData(), global: true},
		{path: p.globalDataPath, global: true},
		{path: canonicalGlobalDataPath(), global: true},
		{path: p.workspacePath},
		{path: naturalWorkspaceSettingsPath(p.workingDir)},
		{path: docread.ReadSlotOf(filepath.Join(p.workingDir, "rush.json"))},
	}
	globals, locals, err := collectSettingsSourceHashes(sources)
	if err != nil {
		return true
	}
	return len(globals)+len(locals) > 0
}

// integrityError is the load-time check's two-document loop over plain paths:
// the global and workspace settings documents are read and verified; an
// unreadable or undecodable document fails closed; a models block without a
// valid cache_rev is a mismatch unless no settings source exists at all.
// Under a lock a stale providers/mcp signature is a mismatch too.
func integrityError(p integrityPaths) error {
	var sections error
	for _, path := range []string{p.globalDataPath, p.workspacePath} {
		if path == "" {
			continue
		}
		data, _, err := docread.ReadStableConfigFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return cfgmodel.ErrModelsEditedDirectly
		}
		doc, err := docread.DecodeSettingsDocument(path, data, docread.Fingerprint{})
		if err != nil {
			// An undecodable document fails closed: it counts as a
			// mismatch, never as an absent models field.
			return cfgmodel.ErrModelsEditedDirectly
		}
		locked := lockExistsForPaths(p)
		if cfgmodel.ModelsIntegrityOf(doc.JSONBytes, locked) != nil {
			return cfgmodel.ErrModelsEditedDirectly
		}
		if locked && sections == nil {
			// Unsigned is a pre-signature file; Load signs it.
			sections = cfgmodel.SectionsIntegrityOf(doc.JSONBytes, true)
		}
	}
	return sections
}

// CheckModelsIntegrityReadOnly re-runs the exact load-time models-integrity
// check (VerifyModelsIntegrityAtLoad's rule) without constructing a
// ConfigStore, loading provider catalogs, or configuring models: raw
// config-file reads only, and it never writes anything. Returns
// cfgmodel.ErrModelsEditedDirectly or ErrProvidersEditedDirectly on a
// mismatch, nil otherwise.
func CheckModelsIntegrityReadOnly(globalDataPath, workspacePath, workingDir string) error {
	return integrityError(integrityPaths{globalDataPath: globalDataPath, workspacePath: workspacePath, workingDir: workingDir})
}

// CheckProcessPasswordReadOnly re-runs CheckProcessPassword's rule over
// plain paths: the process password is verified against the global and
// workspace settings locks, config-file reads only, no store, no writes.
// password "" passes (the writer path's rule); a read failure fails closed
// with the settings lock error; a hash mismatch is ErrWrongPassword.
func CheckProcessPasswordReadOnly(password, globalDataPath, workspacePath, workingDir string) error {
	globals, locals, err := collectSettingsSourceHashes([]settingsLockSource{
		{path: globalDataPath, global: true},
		{path: canonicalGlobalDataPath(), global: true},
		{path: workspacePath},
		{path: naturalWorkspaceSettingsPath(workingDir)},
	})
	if err != nil {
		return settingsLockReadError(err)
	}
	if password == "" {
		return nil
	}
	checks := globals
	if len(checks) == 0 {
		checks = locals
	}
	for _, hash := range checks {
		if !VerifyPassword(password, hash) {
			return ErrWrongPassword
		}
	}
	return nil
}

// CheckGrantPassword refuses a new grant of rights while a settings lock is set
// unless the process password opens it. locked reports that a lock is set.
func CheckGrantPassword(workspacePath, workingDir string) (locked bool, err error) {
	globals, locals, err := collectSettingsSourceHashes([]settingsLockSource{
		{path: datadir.GlobalConfigData(), global: true},
		{path: canonicalGlobalDataPath(), global: true},
		{path: workspacePath},
		{path: naturalWorkspaceSettingsPath(workingDir)},
		{path: filepath.Join(workingDir, "rush.json")},
	})
	if err != nil {
		return true, settingsLockReadError(err)
	}
	checks := globals
	if len(checks) == 0 {
		checks = locals
	}
	if len(checks) == 0 {
		return false, nil
	}
	password := processPassword()
	if password == "" {
		return true, ErrSettingsLocked
	}
	for _, hash := range checks {
		if !VerifyPassword(password, hash) {
			return true, ErrWrongPassword
		}
	}
	return true, nil
}
