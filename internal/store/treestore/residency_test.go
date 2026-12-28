package treestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/stretchr/testify/require"
)

// projectTables belong to the project, not to a session tree. Every other table
// of the shared store is tree-scoped.
var projectTables = map[string]bool{
	"async_hosts": true, "queue_tasks": true, "session_permissions": true,
	"goose_db_version": true, "sqlite_sequence": true,
}

func schemaOf(t *testing.T, conn *sql.DB) map[string]string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(), `SELECT type, name, tbl_name, sql FROM sqlite_master WHERE sql IS NOT NULL`)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var kind, name, table, text string
		require.NoError(t, rows.Scan(&kind, &name, &table, &text))
		if !projectTables[table] && table != "tree_store_marker" {
			out[kind+" "+name] = strings.Join(strings.Fields(text), " ")
		}
	}
	require.NoError(t, rows.Err())
	return out
}

// Fails if any statement of the tree schema migration is dropped or edited, or
// a shared migration adds a tree-scoped table or column alone.
func TestTreeSchemaMatchesSharedStore(t *testing.T) {
	ctx := context.Background()
	shared, err := migrater.OpenWriter(ctx, filepath.Join(t.TempDir(), "shared.db"))
	require.NoError(t, err)
	defer shared.Close()
	require.NoError(t, migrater.Migrate(ctx, shared))
	tree, err := openTreeDB(ctx, t.TempDir(), true)
	require.NoError(t, err)
	defer tree.Close()

	want, got := schemaOf(t, shared), schemaOf(t, tree)
	require.NotEmpty(t, want["table sessions"])
	for name, text := range want {
		require.Equal(t, text, got[name], "tree_migrations lacks or differs: %s", name)
	}
	for name := range got {
		require.Contains(t, want, name, "only the tree schema has it")
	}
}

// Fails if the residency migration defaults to anything but 'shared'.
func TestRecordsWrittenByR2AreShared(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dir := filepath.Join(dataDir, "trees")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	const first = "20261222000001_registry.sql"
	script, err := registryMigrations.ReadFile("registry_migrations/" + first)
	require.NoError(t, err)
	path := filepath.Join(dir, registryName)
	old, err := migrater.OpenWriter(ctx, path)
	require.NoError(t, err)
	require.NoError(t, migrater.ApplyLocked(ctx, old, path, fstest.MapFS{first: {Data: script}}, migrater.MigrateOptions{MayMigrate: true}))
	_, err = old.ExecContext(ctx, `INSERT INTO trees(tree_id, created_at) VALUES('r2', 'then')`)
	require.NoError(t, err)
	_, err = old.ExecContext(ctx, `INSERT INTO session_index(session_id, tree_id) VALUES('r2', 'r2')`)
	require.NoError(t, err)
	require.NoError(t, old.Close())

	s := newStore(t, dataDir, 1)
	got, err := s.Residency(ctx, "r2")
	require.NoError(t, err)
	require.Equal(t, ResidencyShared, got)
	require.NoError(t, s.AddChild(ctx, "child", "r2"))
	got, err = s.Residency(ctx, "child")
	require.NoError(t, err)
	require.Equal(t, ResidencyShared, got)
	_, err = s.Residency(ctx, "unknown")
	require.ErrorIs(t, err, ErrUnknownSession)
}

// Each block names its own breaking change.
func TestOpensAnExistingRegistry(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	// Fails if OpenForLayout opens single without a registry.
	require.Nil(t, OpenForLayout(ctx, dataDir, "single"))
	require.NoDirExists(t, filepath.Join(dataDir, "trees"))

	first := OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, first)
	require.NoError(t, first.Create(ctx, "tree"))
	require.NoError(t, first.Close())

	// Fails if OpenForLayout looks at the layout before the registry file.
	single := OpenForLayout(ctx, dataDir, "single")
	require.NotNil(t, single)
	require.NoError(t, single.AddChild(ctx, "child", "tree"))
	requireTree(t, single, "child", "tree")
	// Fails if Create ignores sharedRoots, or stops dropping the old entry.
	require.NoError(t, single.Create(ctx, "child"))
	requireUnindexed(t, single, "child")
	require.NoError(t, single.Close())
}

func TestDamagedRefusesNewerTreeSchema(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	s := newStore(t, dataDir, 1)
	defer func() { require.NoError(t, s.Close()) }()
	require.NoError(t, s.register(ctx, "future", true))
	dbPath := filepath.Join(s.treeDir("future"), treeDBName)
	latest, err := latestTreeMigrationVersion()
	require.NoError(t, err)
	conns, release, err := s.Lease(ctx, "future")
	require.NoError(t, err)
	_, err = conns.Write.ExecContext(ctx, `INSERT INTO goose_db_version(version_id, is_applied) VALUES(?, 1)`, latest+1)
	require.NoError(t, err)
	release()

	// Fails if Damaged stops refusing schemas newer than the embedded migrations.
	damaged, err := s.Damaged(ctx, "future")
	require.False(t, damaged)
	require.ErrorContains(t, err, "newer than supported version")
	require.ErrorContains(t, err, fmt.Sprint(latest+1))
	resolved, resolveErr := s.Resolve(ctx, "future")
	require.NoError(t, resolveErr)
	require.Equal(t, "future", resolved)
	require.FileExists(t, dbPath)
	require.DirExists(t, filepath.Dir(dbPath))
}

// Fails if OpenForLayout returns nil for a registry that exists and cannot be
// opened.
func TestReportsAnUnopenableRegistry(t *testing.T) {
	ctx := context.Background()
	for _, layout := range []string{"single", "per_tree"} {
		dataDir := t.TempDir()
		dir := filepath.Join(dataDir, "trees")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, registryName), []byte(strings.Repeat("not a database\n", 512)), 0o600))
		s := OpenForLayout(ctx, dataDir, layout)
		require.NotNil(t, s, layout)
		require.True(t, s.Reserving())
		require.ErrorContains(t, s.Unavailable(), registryName)
		require.ErrorContains(t, s.Create(ctx, "a"), registryName)
		require.ErrorContains(t, s.AddChild(ctx, "a", "b"), registryName)
		_, err := s.Resolve(ctx, "a")
		require.ErrorContains(t, err, registryName)
		require.NoError(t, s.Close())
	}
}

// Fails if KeepSchema does not reach openRegistry, openConns or the choice of new
// roots.
func TestKeepSchemaMigratesAndCreatesNothing(t *testing.T) {
	ctx := context.Background()
	empty := t.TempDir()
	require.Nil(t, OpenForLayout(ctx, empty, "per_tree", KeepSchema))
	require.NoDirExists(t, filepath.Join(empty, "trees"))

	dataDir := newSummarized(t)
	latest, err := latestTreeMigrationVersion()
	require.NoError(t, err)
	unapply := func(path, version string) {
		t.Helper()
		conn, err := migrater.OpenWriter(ctx, path)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `DELETE FROM goose_db_version WHERE version_id = `+version)
		require.NoError(t, errors.Join(err, conn.Close()))
	}

	s := OpenForLayout(ctx, dataDir, "per_tree", KeepSchema)
	require.NoError(t, s.Unavailable())
	require.False(t, s.NewRootsInTrees())
	_, err = s.Open(ctx, "root")
	require.NoError(t, err, "a tree of the same schema is used as always")
	require.NoError(t, s.Release("root"))
	unapply(filepath.Join(s.treeDir("root"), treeDBName), fmt.Sprint(latest))
	require.NoError(t, s.evict(ctx, "root"))
	_, err = s.Open(ctx, "root")
	var barred *migrater.SchemaMigrationNotAllowedError
	require.ErrorAs(t, err, &barred)
	require.NoError(t, s.Close())

	unapply(filepath.Join(dataDir, "trees", registryName), "20261224000001")
	s = OpenForLayout(ctx, dataDir, "per_tree", KeepSchema)
	t.Cleanup(func() { _ = s.Close() })
	require.ErrorAs(t, s.Unavailable(), &barred)
}
