package settings

import (
	"log/slog"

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
	if modelsIntegrityMismatch(integrityPaths{
		globalDataPath: s.port.GlobalDataPath(),
		workspacePath:  s.workspacePath(),
		workingDir:     s.port.WorkingDir(),
	}) {
		s.port.SetModelsIntegrity(cfgmodel.ErrModelsEditedDirectly)
		slog.Warn("model settings were changed outside rush")
	}
}

// ModelsIntegrity returns the one-time startup check result. It is computed
// only during Load and never recomputed by reload.
func (s *Store) ModelsIntegrity() error { return s.port.ModelsIntegrity() }
