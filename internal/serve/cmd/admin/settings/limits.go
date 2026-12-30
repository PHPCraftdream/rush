package settingsctl

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
)

var limitsCmd = &cobra.Command{
	Use:   "limits",
	Short: "Show or set the machine-wide limit on simultaneous rush run processes",
	Long: `Show or set the machine-wide limit on simultaneous rush run processes.

` + "`options.max_concurrent_runs`" + ` in the global config (or the
` + "`RUSH_MAX_RUNS`" + ` environment variable) caps how many ` + "`rush run`" + ` processes
run at once on this machine. Extra runs wait in FIFO order for a slot
instead of failing on provider 429s; ` + "`rush run --slot-wait`" + ` bounds
how long a run waits for a slot.

Provider request ceilings use the global-only
options.max_concurrent_requests map, with positive values keyed by provider ID.
Unknown and CLI provider entries are ignored with one warning per ID. CLI
providers are exempt because their subprocesses control their own concurrency.
All settings changes use the normal settings store and honor the settings lock.
Use ` + "`limits set --max-requests provider=4,other=2`" + ` to replace the provider map,
or ` + "`limits clear --max-requests`" + ` to remove it.`,
}

var limitsShowCmd = &cobra.Command{
	Use:   "show",
	Args:  cobra.NoArgs,
	Short: "Show the effective machine-wide run limit",
	RunE: func(cmd *cobra.Command, _ []string) error {
		effective, err := config.ResolveMaxConcurrentRuns()
		if err != nil {
			return err
		}
		if strings.TrimSpace(os.Getenv("RUSH_MAX_RUNS")) != "" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "max_concurrent_runs: %d (RUSH_MAX_RUNS)\n", effective)
		} else if effective != 0 {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "max_concurrent_runs: %d (global config)\n", effective)
		} else {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "max_concurrent_runs: 0 (unlimited)")
		}
		if err != nil {
			return err
		}
		store, err := config.Load("", "", false)
		if err != nil {
			return err
		}
		var requestLimits map[string]int
		if options := store.Config().Options; options != nil {
			requestLimits = options.MaxConcurrentRequests
		}
		keys := make([]string, 0, len(requestLimits))
		for provider := range requestLimits {
			keys = append(keys, provider)
		}
		sort.Strings(keys)
		for _, provider := range keys {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "max_concurrent_requests.%s: %d (global config)\n", provider, requestLimits[provider]); err != nil {
				return err
			}
		}
		return nil
	},
}

var limitsSetCmd = &cobra.Command{
	Use:   "set",
	Args:  cobra.NoArgs,
	Short: "Set the global run or provider request limit",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("max-runs") && cmd.Flags().Changed("max-requests") {
			return errors.New("choose either --max-runs or --max-requests")
		}
		if cmd.Flags().Changed("max-requests") {
			raw, _ := cmd.Flags().GetString("max-requests")
			limits, err := parseProviderRequestLimits(raw)
			if err != nil {
				return err
			}
			store, err := config.Load("", "", false)
			if err != nil {
				return err
			}
			if err := store.SetConfigField(config.ScopeGlobal, "options.max_concurrent_requests", limits); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "max_concurrent_requests: %s (global config)\n", raw)
			return err
		}
		if !cmd.Flags().Changed("max-runs") {
			return errors.New("--max-runs is required (e.g. 3, or 0 = unlimited)")
		}
		n, _ := cmd.Flags().GetInt("max-runs")
		if n < 0 {
			return fmt.Errorf("--max-runs: must be a non-negative integer (got %d)", n)
		}
		store, err := config.Load("", "", false)
		if err != nil {
			return err
		}
		if err := store.SetConfigField(config.ScopeGlobal, "options.max_concurrent_runs", n); err != nil {
			return err
		}
		if n == 0 {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "max_concurrent_runs: 0 (unlimited)")
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "max_concurrent_runs: %d (global config)\n", n)
		return err
	},
}

var limitsClearCmd = &cobra.Command{
	Use:   "clear",
	Args:  cobra.NoArgs,
	Short: "Clear the global run limit (default) or the provider request limits",
	RunE: func(cmd *cobra.Command, _ []string) error {
		store, err := config.Load("", "", false)
		if err != nil {
			return err
		}
		clearRuns, _ := cmd.Flags().GetBool("max-runs")
		clearRequests, _ := cmd.Flags().GetBool("max-requests")
		if clearRuns && clearRequests {
			return errors.New("choose either --max-runs or --max-requests")
		}
		if clearRequests {
			if err := store.RemoveConfigField(config.ScopeGlobal, "options.max_concurrent_requests"); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "max_concurrent_requests cleared")
			return err
		}
		if err := store.RemoveConfigField(config.ScopeGlobal, "options.max_concurrent_runs"); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "max_concurrent_runs cleared (0 = unlimited)")
		return err
	},
}

func parseProviderRequestLimits(raw string) (map[string]int, error) {
	limits := make(map[string]int)
	for _, entry := range strings.Split(raw, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("--max-requests: expected provider=positive-int entries (got %q)", entry)
		}
		n, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("--max-requests: %q must be a positive integer", entry)
		}
		limits[strings.TrimSpace(key)] = n
	}
	if len(limits) == 0 {
		return nil, errors.New("--max-requests: at least one provider=positive-int entry is required")
	}
	return limits, nil
}

var newLimitsCmdOnce sync.Once

// NewLimitsCmd returns the rush limits command tree, registering its flags exactly once.
func NewLimitsCmd() *cobra.Command {
	newLimitsCmdOnce.Do(func() {
		limitsSetCmd.Flags().Int("max-runs", 0, "Ceiling on simultaneous rush run processes on this machine (0 = unlimited)")
		limitsSetCmd.Flags().String("max-requests", "", "Replace global per-provider API request limits (provider=positive-int, comma-separated)")
		limitsClearCmd.Flags().Bool("max-runs", false, "Clear the machine-wide run-process ceiling (the default)")
		limitsClearCmd.Flags().Bool("max-requests", false, "Clear all global per-provider API request limits")
		limitsCmd.AddCommand(limitsShowCmd, limitsSetCmd, limitsClearCmd)
	})
	return cmdkit.DeepFreshCmd(limitsCmd)
}
