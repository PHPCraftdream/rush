package cmdtest

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config"
)

// NoTrustEnv keeps TrustProject from approving, for tests of the consent gate.
const NoTrustEnv = "RUSH_TEST_NO_TRUST"

// TrustProject approves the fixture's project config, as `rush trust --yes`
// would, in a helper process that is about to run the CLI with args.
func TrustProject(args []string) error {
	if os.Getenv(NoTrustEnv) != "" {
		return nil
	}
	flag := func(name string) string {
		for i, arg := range args {
			if value, ok := strings.CutPrefix(arg, name+"="); ok {
				return value
			}
			if arg == name && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	cwd, err := filepath.Abs(flag("--cwd"))
	if err != nil {
		return err
	}
	dataDir := flag("--data-dir")
	workspace := dataDir
	if workspace == "" {
		workspace = filepath.Join(cwd, ".rush")
	}
	present := false
	for _, path := range []string{
		filepath.Join(cwd, "rush.json"), filepath.Join(cwd, "rush.ktav"),
		filepath.Join(cwd, ".rush.json"), filepath.Join(cwd, ".rush.ktav"),
		filepath.Join(cwd, ".mcp.json"),
		filepath.Join(workspace, "rush.json"), filepath.Join(workspace, "rush.ktav"),
	} {
		if _, err := os.Stat(path); err == nil {
			present = true
		}
	}
	if !present {
		return nil
	}
	pending, err := config.PendingProjectCommands(cwd, dataDir)
	if err != nil || len(pending) == 0 {
		// A broken config is the CLI's to report.
		return nil
	}
	return config.ApproveProjectCommands(cwd, dataDir, pending)
}
