package settingsctl

import (
	"errors"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

// NewTrustCmd builds `rush trust`, which grants consent for project commands.
func NewTrustCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trust",
		Short: "Allow this project's config files to run their commands",
		Long: `Allow what this project's config files ask for.

Project config files are rush.ktav / rush.json, their hidden spellings, the
workspace config under .rush/ and .mcp.json. Their MCP servers (local commands
and remote URLs), hooks, $(...) substitutions and worktree hooks run only after
your consent. So do provider settings that send a key elsewhere (base_url, type,
network, options.network) or read an environment variable ($VAR). The command lists what is not allowed yet and records your
consent in the global data directory; a new or changed command needs it again.
Linked git worktrees share the consent of their main checkout. Global config
needs no consent.

--revoke takes the consent for this project back, without a prompt: its
commands are withheld again until the next rush trust. Other projects keep
theirs. A rush process that is already running keeps what it loaded; restart it.

While a settings lock is set (rush lock), allowing needs the settings password
in --password, with or without --yes, and so does --revoke.

Consent covers the command as written, not the scripts it starts.`,
		Example: `
# Review and allow, on a terminal
rush trust

# Allow without a prompt, after reviewing the files
rush trust --yes --cwd ./project

# While settings are locked
rush trust --password <password>

# Take the consent back
rush trust --revoke
`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cwd, err := cmdkit.ResolveCwd(cmd)
			if err != nil {
				return err
			}
			dataDir, _ := cmd.Flags().GetString("data-dir")
			out := cmd.OutOrStdout()
			if revoke, _ := cmd.Flags().GetBool("revoke"); revoke {
				removed, err := config.RevokeProjectCommands(cwd, dataDir)
				if err != nil {
					return fmt.Errorf("revoke consent: %w", err)
				}
				if removed == 0 {
					fmt.Fprintln(out, "Nothing to revoke: this project has no consent.")
					return nil
				}
				fmt.Fprintf(out, "Revoked %d approval(s).\n", removed)
				return nil
			}
			pending, err := config.PendingProjectCommands(cwd, dataDir)
			if err != nil {
				return err
			}
			if len(pending) == 0 {
				fmt.Fprintln(out, "Nothing to allow: no project command is waiting for consent.")
				return nil
			}
			fmt.Fprintf(out, "This project's config files ask for:\n%s", config.ListProjectCommands(pending))
			if err := config.CheckProjectGrantAllowed(cwd, dataDir); err != nil {
				return err
			}
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				if !stdinIsTerminal() {
					return errors.New("nothing allowed: non-interactive consent requires --yes")
				}
				allow, err := cmdkit.Confirm(cmd.InOrStdin(), out, "Allow them for this project? [y/N]: ")
				if err != nil {
					return err
				}
				if !allow {
					return errors.New("nothing allowed")
				}
			}
			if err := config.ApproveProjectCommands(cwd, dataDir, pending); err != nil {
				return fmt.Errorf("record consent: %w", err)
			}
			fmt.Fprintf(out, "Allowed %d command(s).\n", len(pending))
			return nil
		},
	}
	cmd.Flags().Bool("yes", false, "Allow without a prompt")
	cmd.Flags().Bool("revoke", false, "Take back the consent for this project")
	cmd.MarkFlagsMutuallyExclusive("yes", "revoke")
	return cmd
}
