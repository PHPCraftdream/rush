package reports

import (
	"fmt"
	"os"
	"sync"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

var systemPromptCmd = &cobra.Command{
	Use:   "system-prompt",
	Args:  cobra.NoArgs,
	Short: "Print the system prompt that would be sent to the model",
	Long: `Print the system prompt that rush is currently configured to send.

Without --session, prints the default prompt that rush would build for a
fresh session — i.e. the prompt baked from the active model, the registered
tools, the environment description, and the project's RUSH.md if any.

With --session, prints the prompt persisted on that session (set previously
via "rush run --system-prompt[-file]" or the web UI). If the session has
no override yet, the default is printed instead so the output is always
the prompt that would actually be sent on the next turn.`,
	Example: `
# Print the default
rush system-prompt

# Print a specific session's prompt
rush system-prompt --session "pr-42"

# Round-trip: dump, edit, write back via "rush run --system-prompt-file"
rush system-prompt --session "pr-42" > prompt.md
$EDITOR prompt.md
rush run --role smart --system-prompt-file prompt.md --session "pr-42" "..."
  `,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		sessionID, _ := cmd.Flags().GetString("session")

		app, err := cmdkit.SetupApp(cmd)
		if err != nil {
			return err
		}
		defer app.Shutdown()

		if sessionID != "" {
			// Accept either an exact id or a hash prefix, same as `rush run`.
			if sess, lookupErr := cmdkit.ResolveSessionID(ctx, app.Sessions, sessionID); lookupErr == nil {
				sessionID = sess.ID
			}
			sess, getErr := app.Sessions.Get(ctx, sessionID)
			if getErr != nil {
				return fmt.Errorf("session %q not found: %w", sessionID, getErr)
			}
			if sess.SystemPrompt != "" {
				_, _ = fmt.Fprintln(os.Stdout, sess.SystemPrompt)
				return nil
			}
			// Empty override → fall through and print the default. That way
			// `rush system-prompt --session new-id` shows what the next run
			// will actually use, not an empty string.
		}

		built, err := app.AgentCoordinator.BuildSystemPrompt(ctx)
		if err != nil {
			return fmt.Errorf("failed to build default system prompt: %w", err)
		}
		_, _ = fmt.Fprintln(os.Stdout, built)
		return nil
	},
}

// NewSystemPromptCmd returns the rush systemPromptCmd command tree, registering its flags and children
// exactly once (former package init body; lane K2 of the sprint0 cmd split
// removed package init registration). The command object itself is a package
// var that only this constructor mutates.
var newSystemPromptCmdOnce sync.Once

func NewSystemPromptCmd() *cobra.Command {
	newSystemPromptCmdOnce.Do(func() {
		systemPromptCmd.Flags().StringP("session", "s", "", "Print the prompt for this session (id or hash prefix). Defaults shown if the session has no override.")
	})
	return cmdkit.DeepFreshCmd(systemPromptCmd)
}
