package settings

import (
	"log/slog"
	"os"

	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	"github.com/PHPCraftdream/rush/internal/config/io/slots"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
)

// AnyLockExists reports whether any settings lock file is present.
// A read error counts as "lock exists" and fails closed.
func (s *Store) AnyLockExists() bool {
	return lockExistsForPaths(integrityPaths{
		globalDataPath: s.port.GlobalDataPath(),
		workspacePath:  s.workspacePath(),
		workingDir:     s.port.WorkingDir(),
	})
}

// VerifyModelsIntegrityAtLoad performs the one-time startup check. It never
// fails Load and never writes anything; it only records the result.
func (s *Store) VerifyModelsIntegrityAtLoad() {
	if s.port.ModelsIntegrity() != nil {
		return
	}
	if err := integrityError(integrityPaths{
		globalDataPath: s.port.GlobalDataPath(),
		workspacePath:  s.workspacePath(),
		workingDir:     s.port.WorkingDir(),
	}); err != nil {
		s.port.SetModelsIntegrity(err)
		slog.Warn("settings were changed outside rush", "error", err)
	}
}

// SealSections returns after with the providers/mcp signature refreshed. Only
// a locked settings document whose previous bytes verify is signed, so a
// direct edit is never blessed by a later write.
func (s *Store) SealSections(path string, before []byte, after string) (string, error) {
	if !s.isSettingsDocument(path) || !s.AnyLockExists() || cfgmodel.SectionsIntegrityOf(before, false) != nil {
		return after, nil
	}
	return cfgmodel.ApplySectionsIntegrity(after)
}

func (s *Store) isSettingsDocument(path string) bool {
	return sameDocument(path, s.port.GlobalDataPath()) || sameDocument(path, s.workspacePath()) ||
		sameDocument(path, naturalWorkspaceSettingsPath(s.port.WorkingDir()))
}

func sameDocument(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return docread.LegacySlotOf(docread.NormalizeReloadPath(a)) == docread.LegacySlotOf(docread.NormalizeReloadPath(b))
}

// SealUnsignedSections signs documents locked before the providers/mcp
// signature existed. A wrong process password writes nothing.
func (s *Store) SealUnsignedSections() {
	if s.port.ModelsIntegrity() != nil || !s.AnyLockExists() || s.CheckProcessPassword() != nil {
		return
	}
	for _, path := range []string{s.port.GlobalDataPath(), s.workspacePath()} {
		if err := s.sealDocument(path, cfgmodel.SectionsUnsigned); err != nil {
			slog.Warn("Failed to sign provider settings", "path", path, "error", err)
		}
	}
}

// sealDocument signs the document at path when needed reports so.
func (s *Store) sealDocument(path string, needed func([]byte) bool) error {
	if path == "" {
		return nil
	}
	doc, err := docread.ReadSettingsDocument(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !needed(doc.JSONBytes) {
		return nil
	}
	return s.writeSettingsLockRaw(slots.WriteTargetSlot(path), func(data []byte) (string, error) {
		if !needed(data) {
			return string(data), nil
		}
		return cfgmodel.ApplySectionsIntegrity(string(data))
	})
}

// ModelsIntegrity returns the one-time startup check result. It is computed
// only during Load and never recomputed by reload.
func (s *Store) ModelsIntegrity() error { return s.port.ModelsIntegrity() }
