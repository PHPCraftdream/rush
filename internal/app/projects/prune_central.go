package projects

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

// CentralStorePrune describes a missing project's central store.
type CentralStorePrune struct {
	Project  Project
	MainRoot string
	StoreDir string
	Bytes    int64
	Removing bool
}

// PreviewCentralStorePrune lists safe candidates, busy stores, and problems.
func PreviewCentralStorePrune(busy func(string) (string, error)) ([]CentralStorePrune, []string, []error) {
	list, err := Load()
	if err != nil {
		return nil, nil, []error{fmt.Errorf("unreadable projects registry: %w", err)}
	}
	var candidates []CentralStorePrune
	var kept []string
	var problems []error
	for _, project := range list.Projects {
		_, projectErr := os.Lstat(project.Path)
		if projectErr != nil && !errors.Is(projectErr, os.ErrNotExist) {
			problems = append(problems, fmt.Errorf("unreadable project folder %s: %w", project.Path, projectErr))
			continue
		}
		if projectErr == nil || !confirmedMissingPath(project.Path, project.PathVolumeID) {
			continue
		}
		original, err := datadir.StorePrunePath(project.Path)
		if err != nil {
			problems = append(problems, fmt.Errorf("undecidable central store for %s: %w", project.Path, err))
			continue
		}
		if pruneLexicalPath(project.DataDir) != pruneLexicalPath(original) {
			continue
		}
		marker := removingStorePath(original)
		store, removing, present, err := selectPruneStore(original, marker)
		if err != nil {
			if errors.Is(err, errPruneBothStores) {
				kept = append(kept, fmt.Sprintf("%s: both original and removing paths exist", project.Path))
			} else {
				problems = append(problems, fmt.Errorf("undecidable central store %s: %w", original, err))
			}
			continue
		}
		if !present {
			continue
		}
		reason, err := validatePruneRegistration(project, list.Projects, original, store)
		if errors.Is(err, datadir.ErrRelinked) {
			kept = append(kept, fmt.Sprintf("%s: %v", project.Path, err))
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("undecidable central store %s: %w", store, err))
			continue
		}
		if reason != "" {
			kept = append(kept, fmt.Sprintf("%s: %s", project.Path, reason))
			continue
		}
		bytes, err := pruneTreeBytes(store)
		if err != nil {
			problems = append(problems, fmt.Errorf("unreadable central store %s: %w", store, err))
			continue
		}
		busyReason, err := storeBusyReason(busy, store)
		if err != nil {
			problems = append(problems, fmt.Errorf("undecidable busy state for %s: %w", store, err))
			continue
		}
		if busyReason != "" {
			kept = append(kept, fmt.Sprintf("%s: busy: %s", project.Path, busyReason))
			continue
		}
		candidates = append(candidates, CentralStorePrune{Project: project, MainRoot: project.Path, StoreDir: store, Bytes: bytes, Removing: removing})
	}
	return candidates, kept, problems
}

// PruneCentralStores removes eligible stores and reports registrations retained after preview.
func PruneCentralStores(candidates []CentralStorePrune, busy func(string) (string, error)) ([]CentralStorePrune, []string, error) {
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	path := projectsFilePath()
	ctx, cancel := context.WithTimeout(context.Background(), registerLockTimeout)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, path+".lock")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to lock projects file %s: %w", path, err)
	}
	defer lock.Release()
	mu.Lock()
	defer mu.Unlock()
	list, err := loadLocked()
	if err != nil {
		return nil, nil, err
	}
	removed := make([]CentralStorePrune, 0, len(candidates))
	var kept []string
	var problems []error
	for _, candidate := range candidates {
		index := registeredProjectIndex(list.Projects, candidate.Project)
		if index < 0 {
			kept = append(kept, fmt.Sprintf("%s: registration changed after preview", candidate.MainRoot))
			continue
		}
		current := list.Projects[index]
		_, projectErr := os.Lstat(current.Path)
		if projectErr != nil && !errors.Is(projectErr, os.ErrNotExist) {
			problems = append(problems, fmt.Errorf("unreadable project folder %s: %w", current.Path, projectErr))
			continue
		}
		if current.Path != candidate.MainRoot || current.PathVolumeID != candidate.Project.PathVolumeID || current.DataVolumeID != candidate.Project.DataVolumeID || projectErr == nil || !confirmedMissingPath(current.Path, current.PathVolumeID) {
			kept = append(kept, fmt.Sprintf("%s: registration changed or project path is no longer confirmed missing", candidate.MainRoot))
			continue
		}
		original, err := datadir.StorePrunePath(current.Path)
		if err != nil || pruneLexicalPath(current.DataDir) != pruneLexicalPath(original) {
			kept = append(kept, fmt.Sprintf("%s: store path changed after preview", candidate.MainRoot))
			continue
		}
		marker := removingStorePath(original)
		wantStore := original
		if candidate.Removing {
			wantStore = marker
		}
		if pruneCanonicalPath(candidate.StoreDir) != pruneCanonicalPath(wantStore) {
			kept = append(kept, fmt.Sprintf("%s: store path changed after preview", candidate.StoreDir))
			continue
		}
		store, removing, present, err := selectPruneStore(original, marker)
		if err != nil {
			if errors.Is(err, errPruneBothStores) {
				kept = append(kept, fmt.Sprintf("%s: both original and removing paths exist", current.Path))
			} else {
				problems = append(problems, fmt.Errorf("undecidable central store state for %s: %w", original, err))
			}
			continue
		}
		if !present || removing != candidate.Removing || pruneCanonicalPath(store) != pruneCanonicalPath(wantStore) {
			kept = append(kept, fmt.Sprintf("%s: store state changed after preview", original))
			continue
		}
		check := func(path string) (string, error) {
			_, projectErr := os.Lstat(current.Path)
			if projectErr != nil && !errors.Is(projectErr, os.ErrNotExist) {
				return "", fmt.Errorf("unreadable project folder %s: %w", current.Path, projectErr)
			}
			reason, checkErr := validatePruneRegistration(current, list.Projects, original, path)
			if errors.Is(checkErr, datadir.ErrRelinked) {
				return checkErr.Error(), nil
			}
			if checkErr != nil {
				return "", fmt.Errorf("undecidable central store %s: %w", path, checkErr)
			}
			if reason != "" {
				return reason, nil
			}
			busyReason, busyErr := storeBusyReason(busy, path)
			if busyErr != nil {
				return "", fmt.Errorf("undecidable busy state for %s: %w", path, busyErr)
			}
			if busyReason != "" {
				return "busy: " + busyReason, nil
			}
			return "", nil
		}
		reason, checkErr := check(store)
		if checkErr != nil {
			problems = append(problems, checkErr)
			continue
		}
		if reason != "" {
			kept = append(kept, fmt.Sprintf("%s: %s", candidate.MainRoot, reason))
			continue
		}
		bytes, err := pruneTreeBytes(store)
		if err != nil {
			problems = append(problems, fmt.Errorf("unreadable central store %s: %w", store, err))
			continue
		}
		// Check again after measuring so late locks and relinks win over a size change.
		reason, checkErr = check(store)
		if checkErr != nil {
			problems = append(problems, checkErr)
			continue
		}
		if reason != "" {
			kept = append(kept, fmt.Sprintf("%s: %s", candidate.MainRoot, reason))
			continue
		}
		checkedStore, checkedRemoving, checkedPresent, stateErr := selectPruneStore(original, marker)
		if stateErr != nil {
			if errors.Is(stateErr, errPruneBothStores) {
				kept = append(kept, fmt.Sprintf("%s: removing path appeared during prune", candidate.MainRoot))
			} else {
				problems = append(problems, fmt.Errorf("undecidable central store state for %s: %w", original, stateErr))
			}
			continue
		}
		if !checkedPresent || checkedRemoving != removing || pruneCanonicalPath(checkedStore) != pruneCanonicalPath(store) {
			kept = append(kept, fmt.Sprintf("%s: store state changed after preview", original))
			continue
		}
		if bytes != candidate.Bytes {
			kept = append(kept, fmt.Sprintf("%s: store changed after preview", store))
			continue
		}
		claimed := false
		if !removing {
			if _, err := os.Lstat(marker); err == nil {
				kept = append(kept, fmt.Sprintf("%s: removing path appeared after preview", candidate.MainRoot))
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Errorf("cannot inspect removing path %s: %w", marker, err))
				continue
			}
			if err := os.Rename(store, marker); err != nil {
				reason, checkErr := check(store)
				if checkErr != nil {
					problems = append(problems, checkErr)
				} else if reason != "" {
					kept = append(kept, fmt.Sprintf("%s: %s", candidate.MainRoot, reason))
				} else {
					problems = append(problems, fmt.Errorf("mark store removing %s: %w", store, err))
				}
				continue
			}
			store = marker
			claimed = true
		}
		// A relink or lock can appear between the initial check and the rename.
		reason, checkErr = check(store)
		if checkErr != nil {
			if claimed {
				checkErr = restorePruneStore(store, original, checkErr)
			}
			problems = append(problems, checkErr)
			continue
		}
		if reason != "" {
			if claimed {
				if restoreErr := restorePruneStore(store, original, nil); restoreErr != nil {
					problems = append(problems, restoreErr)
					continue
				}
			}
			kept = append(kept, fmt.Sprintf("%s: %s", candidate.MainRoot, reason))
			continue
		}
		// From here on there is no way back: what fails is finished by the next run.
		if removeErr := removePruneStore(store); removeErr != nil {
			problems = append(problems, fmt.Errorf("remove %s: %w", store, removeErr))
			continue
		}
		list.Projects = append(list.Projects[:index], list.Projects[index+1:]...)
		removed = append(removed, candidate)
	}
	if len(removed) > 0 {
		if err := saveLocked(list); err != nil {
			problems = append(problems, fmt.Errorf("save projects registry: %w", err))
		}
	}
	return removed, kept, errors.Join(problems...)
}

// removePruneStore deletes a renamed store. project.json goes last, so what an
// interrupted deletion leaves is still recognised as this project's store.
func removePruneStore(store string) error {
	entries, err := os.ReadDir(store)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), "project.json") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(store, entry.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(store, "project.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(store)
}

func registeredProjectIndex(registered []Project, project Project) int {
	found := -1
	for i, other := range registered {
		if other.Path == project.Path && other.DataDir == project.DataDir {
			if found >= 0 {
				return -1
			}
			found = i
		}
	}
	return found
}

func validatePruneRegistration(project Project, registered []Project, original, store string) (string, error) {
	if !confirmedMissingPath(project.Path, project.PathVolumeID) {
		return "project path is no longer confirmed missing", nil
	}
	if pruneLexicalPath(project.DataDir) != pruneLexicalPath(original) {
		return "registered data directory is not the central store", nil
	}
	if err := datadir.ValidateCentralStore(project.Path, store); err != nil {
		marker := removingStorePath(original)
		if pruneLexicalPath(store) != pruneLexicalPath(marker) || !missingProjectMetadataError(err, filepath.Join(store, "project.json")) {
			return "", err
		}
		info, statErr := os.Lstat(store)
		if statErr != nil {
			return "", statErr
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("central store %s is not a regular directory", store)
		}
		entries, readErr := os.ReadDir(store)
		if readErr != nil {
			return "", readErr
		}
		if len(entries) != 0 {
			return "", err
		}
	}
	matches := 0
	for _, other := range registered {
		if other.Path == project.Path && other.DataDir == project.DataDir {
			matches++
			continue
		}
		if pruneCanonicalPath(other.Path) == pruneCanonicalPath(project.Path) {
			return fmt.Sprintf("duplicate or aliased registration %s", other.Path), nil
		}
		for _, target := range []string{original, removingStorePath(original)} {
			if prunePathContains(pruneCanonicalPath(target), pruneCanonicalPath(other.Path)) {
				return fmt.Sprintf("store contains registered working path %s", other.Path), nil
			}
			if other.DataDir != "" && prunePathsOverlap(other.DataDir, target) {
				return fmt.Sprintf("store is shared with registration %s", other.Path), nil
			}
		}
		pointed, err := datadir.ResolveProjectPointer(other.Path)
		for _, target := range []string{original, store} {
			if pointed != "" && prunePathsOverlap(pointed, target) {
				return fmt.Sprintf("store is pointed to by registration %s", other.Path), nil
			}
		}
		// A pointer to a store that is gone names its target and was compared above.
		if err != nil && pointed == "" {
			return "", fmt.Errorf("read pointer for registered project %s: %w", other.Path, err)
		}
	}
	if matches != 1 {
		return fmt.Sprintf("project has %d duplicate registrations", matches), nil
	}
	return "", nil
}

func missingProjectMetadataError(err error, metadataPath string) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr) && pathErr.Path == metadataPath && errors.Is(pathErr.Err, os.ErrNotExist)
}

func prunePathsOverlap(a, b string) bool {
	a, b = pruneCanonicalPath(a), pruneCanonicalPath(b)
	return prunePathContains(a, b) || prunePathContains(b, a)
}

func prunePathContains(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

var errPruneBothStores = errors.New("both original and removing paths exist")

func selectPruneStore(original, marker string) (string, bool, bool, error) {
	_, originalErr := os.Lstat(original)
	_, markerErr := os.Lstat(marker)
	originalExists := originalErr == nil
	markerExists := markerErr == nil
	if originalErr != nil && !errors.Is(originalErr, os.ErrNotExist) {
		return "", false, false, originalErr
	}
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return "", false, false, markerErr
	}
	if originalExists && markerExists {
		return "", false, false, errPruneBothStores
	}
	if markerExists {
		return marker, true, true, nil
	}
	return original, false, originalExists, nil
}

func removingStorePath(store string) string {
	return filepath.Join(filepath.Dir(store), ".removing-"+filepath.Base(store))
}

func centralStoreRemoving(project Project) bool {
	store, err := datadir.StorePrunePath(project.Path)
	if err != nil || pruneCanonicalPath(project.DataDir) != pruneCanonicalPath(store) {
		return false
	}
	_, err = os.Lstat(removingStorePath(store))
	return !errors.Is(err, os.ErrNotExist)
}

func storeBusyReason(busy func(string) (string, error), store string) (string, error) {
	if busy == nil {
		return "busy check unavailable", nil
	}
	return busy(store)
}

func restorePruneStore(store, original string, cause error) error {
	if _, err := os.Lstat(original); err == nil {
		return errors.Join(cause, fmt.Errorf("cannot restore %s because destination already exists", original))
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("cannot inspect restore destination %s: %w", original, err))
	}
	if err := os.Rename(store, original); err != nil {
		return errors.Join(cause, fmt.Errorf("restore %s: %w", original, err))
	}
	return cause
}

func pruneTreeBytes(root string) (int64, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, fmt.Errorf("store %s is not a regular directory", root)
	}
	var total int64
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("store contains link %s", path)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("store contains non-regular file %s", path)
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func pruneLexicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = filepath.Clean(abs)
	} else {
		path = filepath.Clean(path)
	}
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}

// pruneCanonicalPath resolves links also above a path that does not exist.
func pruneCanonicalPath(path string) string {
	if path == "" {
		return ""
	}
	return pruneLexicalPath(datadir.CanonicalPath(path))
}
