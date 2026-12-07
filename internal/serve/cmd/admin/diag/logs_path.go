package diag

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/spf13/cobra"
)

var logsPathCmd = &cobra.Command{
	Use:   "path",
	Args:  cobra.NoArgs,
	Short: "Print the path to the rush log file",
	Long: `Print the full path to the rush log file (<data-dir>/logs/rush.log)
and its size in bytes, or "(does not exist)" when the file is absent.
This prints the resolved path and size only; it does not write to the
log file or the session store.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, _ := cmd.Flags().GetString("cwd")
		dataDir, _ := cmd.Flags().GetString("data-dir")
		cfg, err := config.Load(cwd, dataDir, false, config.WithCLIModels(cliprovider.AvailableCLIModels))
		if err != nil {
			return err
		}
		p := filepath.Join(cfg.Config().Options.DataDirectory, "logs", "rush.log")
		info, err := os.Stat(p)
		if err != nil {
			fmt.Println(p, "(does not exist)")
		} else {
			fmt.Printf("%s (%d bytes)\n", p, info.Size())
		}
		return nil
	},
}
