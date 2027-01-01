package apisessions

import (
	"context"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/serve/client/apiclient"
	"github.com/spf13/cobra"
)

func NewAPIInjectCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "inject SESSION TEXT", Short: "Inject text into a remote session", Long: "Inject text into the active run in a remote session." + APILeafHelp, Example: `rush api inject abc123 "Additional context"`, Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return APIWithClient(cmd, func(c *apiclient.Client, ctx context.Context) error {
			if err := c.Inject(ctx, args[0], args[1], false); err != nil {
				return APIClientError(err)
			}
			if APIJSON(cmd) {
				return PrintAPIJSON(cmd, map[string]any{"session_id": args[0], "injected": true})
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Injected")
			return err
		})
	}}
	return cmd
}

func NewAPICancelRunCmd() *cobra.Command {
	return &cobra.Command{Use: "cancel RUN", Short: "Cancel a remote run", Long: "Request cancellation of a remote run. This is shorthand for `rush api runs cancel RUN`." + APILeafHelp, Example: "rush api cancel run123", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return APIWithClient(cmd, func(c *apiclient.Client, ctx context.Context) error {
			result, err := c.CancelRun(ctx, args[0])
			if err != nil {
				return APIClientError(err)
			}
			return PrintAPICancellation(cmd, result)
		})
	}}
}

// PrintAPICancellation prints the ended run, or only the state when the server just accepted the request.
func PrintAPICancellation(cmd *cobra.Command, result apiclient.RunCancellation) error {
	if result.Run != nil {
		return PrintAPISingle(cmd, result.Run)
	}
	if APIJSON(cmd) {
		return PrintAPIJSON(cmd, struct {
			Status int    `json:"status"`
			State  string `json:"state"`
		}{result.Status, result.State})
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Cancellation accepted (HTTP %d; state %s)\n", result.Status, result.State)
	return err
}
