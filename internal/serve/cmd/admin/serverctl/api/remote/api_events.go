package remotectl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/client/apiclient"
	apiruns "github.com/PHPCraftdream/rush/internal/serve/cmd/admin/serverctl/api/runs"
	apisessions "github.com/PHPCraftdream/rush/internal/serve/cmd/admin/serverctl/api/sessions"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/spf13/cobra"
)

const apiEventsDefaultIdle = time.Second

// APIEventsIdleTimerForTesting, when non-nil, replaces the constructor of the
// timer that schedules the non-follow replay idle exit. Tests may install a
// lazy timer whose constructor does nothing and that arms only on the
// Reset(s) the command performs after receiving events, so the idle window
// cannot start before the replay is delivered. Production leaves it nil,
// which still constructs an ordinary time.NewTimer(idle) at command start;
// semantics are unchanged. Test support only: never set it outside tests.
type APIEventsIdleTimer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

var APIEventsIdleTimerForTesting func(time.Duration) APIEventsIdleTimer

type realAPIEventsIdleTimer struct{ timer *time.Timer }

func (t realAPIEventsIdleTimer) C() <-chan time.Time        { return t.timer.C }
func (t realAPIEventsIdleTimer) Stop() bool                 { return t.timer.Stop() }
func (t realAPIEventsIdleTimer) Reset(d time.Duration) bool { return t.timer.Reset(d) }

func NewAPIEventsCmd() *cobra.Command {
	var after string
	var follow bool
	var idle time.Duration
	cmd := &cobra.Command{Use: "events SESSION", Short: "Stream remote session events", Long: "Read session events using resumable SSE. Without --follow, exit after the replay has been idle for --idle; --follow keeps streaming until interrupted." + apisessions.ApiLeafHelp, Example: "rush api events abc123 --after 42 --follow", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var last uint64
		if after != "" {
			parsed, err := strconv.ParseUint(after, 10, 64)
			if err != nil {
				return apisessions.ApiConfigurationError(err)
			}
			last = parsed
		}
		if idle <= 0 {
			return apisessions.ApiConfigurationError(fmt.Errorf("--idle must be positive"))
		}
		ctx, cancel, err := apisessions.ApiCommandContext(cmd, 0)
		if err != nil {
			return err
		}
		defer cancel()
		ctx, stop, interrupted := apiruns.ApiSignalContext(ctx)
		defer stop()
		client, err := apisessions.NewAPIClient(cmd)
		if err != nil {
			return err
		}
		// The stream has its own cancel: apisessions.ApiCommandContext's cancel is a no-op
		// when no --timeout is set, so it cannot stop the reader goroutine.
		streamCtx, stopStream := context.WithCancel(ctx)
		defer stopStream()
		events, done := client.Events(streamCtx, args[0], apiclient.EventsOptions{LastEventID: last, MaxReconnects: 1000})
		newIdleTimer := APIEventsIdleTimerForTesting
		if newIdleTimer == nil {
			newIdleTimer = func(d time.Duration) APIEventsIdleTimer { return realAPIEventsIdleTimer{time.NewTimer(d)} }
		}
		timer := newIdleTimer(idle)
		defer timer.Stop()
		for {
			select {
			case event, ok := <-events:
				if !ok {
					if err := done(); err != nil {
						return apisessions.ApiClientError(err)
					}
					return nil
				}
				if !timer.Stop() {
					select {
					case <-timer.C():
					default:
					}
				}
				timer.Reset(idle)
				if apisessions.ApiJSON(cmd) {
					if err := apisessions.PrintAPIJSON(cmd, event); err != nil {
						return err
					}
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "%s\n", event.Data)
				}
			case <-timer.C():
				if !follow {
					stopStream()
					if err := done(); err != nil && !errors.Is(err, context.Canceled) {
						return apisessions.ApiClientError(err)
					}
					return nil
				}
				timer.Reset(idle)
			case <-ctx.Done():
				if interrupted() {
					return apisessions.InterruptedAPIError()
				}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return cliout.NewExitCodeError(5, ctx.Err())
				}
				return apisessions.ApiClientError(ctx.Err())
			}
		}
	}}
	cmd.Flags().StringVar(&after, "after", "", "Resume after this numeric event id")
	cmd.Flags().BoolVar(&follow, "follow", false, "Follow the event stream until interrupted")
	cmd.Flags().DurationVar(&idle, "idle", apiEventsDefaultIdle, "Idle duration before non-follow replay exits")
	return cmd
}
