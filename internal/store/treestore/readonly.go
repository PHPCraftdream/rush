package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
)

// OpenReadOnly is the router of an observer: it creates no folder and migrates
// nothing. Nil means every session is in the shared store; a registry that
// cannot be used is reported by Unavailable.
func OpenReadOnly(ctx context.Context, dataDir string) *Store {
	if dataDir == "" {
		return nil
	}
	dir := filepath.Join(dataDir, "trees")
	path := filepath.Join(dir, registryName)
	orphans := hasTreeDirs(dir)
	if !fileMayExist(path) {
		if !orphans {
			return nil
		}
		return unavailableStore(dir, fmt.Errorf("tree registry %s is missing but tree folders exist", path))
	}
	registry, err := openReadOnlyDB(ctx, path)
	var columns, residency int
	if err == nil {
		err = registry.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(name = 'residency'), 0) FROM pragma_table_info('trees')`).Scan(&columns, &residency)
		if err == nil && columns == 0 && orphans {
			err = errors.New("no trees table")
		}
		// No residency column: written by R2, so every tree is shared.
		if err != nil || residency == 0 {
			_ = registry.Close()
		}
	}
	if err != nil {
		return unavailableStore(dir, fmt.Errorf("tree registry %s cannot be opened: %w", path, err))
	}
	if residency == 0 {
		return nil
	}
	s := &Store{
		dir: dir, registry: registry, maxOpen: DefaultMaxOpen, entries: make(map[string]*entry),
		reserve: true, readOnly: true,
	}
	s.unhook = dbconn.OnClose(dataDir, s.forceClose)
	return s
}

// DiskUsage counts the tree databases of a data directory and the bytes of all
// files next to them, the registry included; it opens none.
func DiskUsage(dataDir string) (trees int, bytes int64, err error) {
	dir := filepath.Join(dataDir, "trees")
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // removed meanwhile, or there are no trees
			}
			return err
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Name() == treeDBName {
			trees++
		}
		bytes += info.Size()
		return nil
	})
	return trees, bytes, err
}

func openReadOnlyDB(ctx context.Context, path string) (*sql.DB, error) {
	conn, err := migrater.OpenReadDB(path)
	if err != nil {
		return nil, err
	}
	// The handle is cached, so the caller's cancellation must not decide it.
	pingCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := conn.PingContext(pingCtx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// openReadConns serves both handles from one read-only pool.
func openReadConns(ctx context.Context, dir string) (Conns, error) {
	conn, err := openReadOnlyDB(ctx, filepath.Join(dir, treeDBName))
	if err != nil {
		return Conns{}, err
	}
	return Conns{Write: conn, Read: conn}, nil
}
