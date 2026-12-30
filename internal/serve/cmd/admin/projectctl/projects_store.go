package projectctl

import (
	"fmt"
	"io"
	"path/filepath"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

func newStoreCmd() *cobra.Command {
	return &cobra.Command{
		Use:       "store [user|project]",
		Short:     "Show or choose where this project keeps its data",
		Args:      cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
		ValidArgs: []string{"user", "project"},
		Long: `Show the data directory of the current project, or choose its place.

A project without data of its own keeps it in the user folder, under
"projects" in the global data directory (RUSH_PROJECT_DATA_DIR names another
parent). ` + "`store project`" + ` sets the flag file .rush/store-local in the main
checkout, and the data goes to <project>/.rush, also for its linked worktrees.
` + "`store user`" + ` removes the flag. No data is moved, and a project that already has
sessions in .rush keeps using them there. RUSH_PROJECT_STORE=0 keeps the data of
all new projects in their own folders.`,
		RunE: storeRun,
	}
}

func storeRun(cmd *cobra.Command, args []string) error {
	cwd, err := cmdkit.ResolveCwd(cmd)
	if err != nil {
		return err
	}
	root := datadir.ProjectMainRoot(cwd)
	pointed, pointerErr := datadir.ResolveProjectPointer(root)
	local := filepath.Join(root, cfgmodel.DefaultDataDirectory)
	if len(args) == 0 {
		dir, err := config.ResolveDataDirectory(cwd, cmdkit.CmdFlagString(cmd, "data-dir"))
		if err != nil {
			if pointerErr == nil || pointed == "" {
				return err
			}
			dir = pointed
		}
		return reportStore(cmd.OutOrStdout(), root, dir, args, pointed, pointerErr)
	}

	// Check before changing the local flag: workspace settings live in this store.
	if err := config.SettingsWriteAllowed(cwd); err != nil {
		return err
	}
	if args[0] == "user" && pointerErr != nil {
		return pointerErr
	}
	if err := datadir.SetLocalStoreFlag(cwd, args[0] == "project"); err != nil {
		return err
	}
	if args[0] == "project" && pointerErr != nil {
		return reportStore(cmd.OutOrStdout(), root, local, args, pointed, pointerErr)
	}
	dir, err := config.ResolveDataDirectory(cwd, cmdkit.CmdFlagString(cmd, "data-dir"))
	if err != nil {
		return err
	}
	return reportStore(cmd.OutOrStdout(), root, dir, args, "", nil)
}

func reportStore(w io.Writer, root, dir string, args []string, brokenTarget string, pointerErr error) error {
	if _, err := fmt.Fprintln(w, dir); err != nil {
		return err
	}
	if pointerErr != nil {
		_, err := fmt.Fprintf(w, "Broken project store target: %s (%v)\n", brokenTarget, pointerErr)
		return err
	}
	if len(args) == 0 {
		return nil
	}
	local := filepath.Join(root, cfgmodel.DefaultDataDirectory)
	if args[0] == "user" && datadir.SameDir(dir, local) {
		_, err := fmt.Fprintln(w, "The project already has data in this folder and keeps using it.")
		return err
	}
	dataDirs, err := datadir.MainDataDirs(root)
	if err != nil {
		return err
	}
	for _, other := range dataDirs[1:] {
		if datadir.SameDir(other, dir) || datadir.SameDir(other, local) && !datadir.HasLocalStore(root) {
			continue
		}
		if _, err := fmt.Fprintf(w, "Earlier sessions and workspace settings stay in %s; pass it as --data-dir to use them.\n", other); err != nil {
			return err
		}
	}
	return nil
}
