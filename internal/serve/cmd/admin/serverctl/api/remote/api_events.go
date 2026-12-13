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

type apiEventsIdleTimer interface {
	C() <-chan time.Time
	Stop() bool
	Reset(time.Duration) bool
}

type apiEventsIdleTimerFactory func(time.Duration) apiEventsIdleTimer

func newAPIEventsIdleTimer(d time.Duration) apiEventsIdleTimer {
	return realAPIEventsIdleTimer{time.NewTimer(d)}
}

type realAPIEventsIdleTimer struct{ timer *time.Timer }

func (t realAPIEventsIdleTimer) C() <-chan time.Time        { return t.timer.C }
func (t realAPIEventsIdleTimer) Stop() bool                 { return t.timer.Stop() }
func (t realAPIEventsIdleTimer) Reset(d time.Duration) bool { return t.timer.Reset(d) }

func NewAPIEventsCmd() *cobra.Command {
	return newAPIEventsCmd(newAPIEventsIdleTimer)
}

func newAPIEventsCmd(newIdleTimer apiEventsIdleTimerFactory) *cobra.Command {
	var after string
	var follow bool
	var idle time.Duration
	cmd := &cobra.Command{Use: "events SESSION", Short: "Stream remote session events", Long: "Read session events using resumable SSE. Without --follow, exit after the replay has been idle for --idle; --follow keeps streaming until interrupted." + apisessions.APILeafHelp, Example: "rush api events abc123 --after 42 --follow", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		var last uint64
		if after != "" {
			parsed, err := strconv.ParseUint(after, 10, 64)
			if err != nil {
				return apisessions.APIConfigurationError(err)
			}
			last = parsed
		}
		if idle <= 0 {
			return apisessions.APIConfigurationError(fmt.Errorf("--idle must be positive"))
		}
		ctx, cancel, err := apisessions.APICommandContext(cmd, 0)
		if err != nil {
			return err
		}
		defer cancel()
		ctx, stop, interrupted := apiruns.APISignalContext(ctx)
		defer stop()
		client, err := apisessions.NewAPIClient(cmd)
		if err != nil {
			return err
		}
		// The stream has its own cancel: apisessions.APICommandContext's cancel is a no-op
		// when no --timeout is set, so it cannot stop the reader goroutine.
		streamCtx, stopStream := context.WithCancel(ctx)
		defer stopStream()
		events, done := client.Events(streamCtx, args[0], apiclient.EventsOptions{LastEventID: last, MaxReconnects: 1000})
		onEvent := func(event apiclient.Event) error {
			if apisessions.APIJSON(cmd) {
				return apisessions.PrintAPIJSON(cmd, event)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\n", event.Data)
			return nil
		}
		if err := runAPIEventsIdleLoop(ctx, follow, idle, events, done,
			onEvent, finishAPIEventsStream(stopStream, done), newIdleTimer, interrupted); err != nil {
			return err
		}
		return nil
	}}
	cmd.Flags().StringVar(&after, "after", "", "Resume after this numeric event id")
	cmd.Flags().BoolVar(&follow, "follow", false, "Follow the event stream until interrupted")
	cmd.Flags().DurationVar(&idle, "idle", apiEventsDefaultIdle, "Idle duration before non-follow replay exits")
	return cmd
}

type apiEventsFinishStream func() error

func finishAPIEventsStream(stopStream func(), done func() error) apiEventsFinishStream {
	return func() error {
		stopStream()
		if err := done(); err != nil && !errors.Is(err, context.Canceled) {
			return apisessions.APIClientError(err)
		}
		return nil
	}
}

func runAPIEventsIdleLoop(ctx context.Context, follow bool, idle time.Duration, events <-chan apiclient.Event, done func() error, onEvent func(apiclient.Event) error, finishStream apiEventsFinishStream, newIdleTimer apiEventsIdleTimerFactory, interrupted func() bool) error {
	timer := newIdleTimer(idle)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-events:
			if !ok {
				if err := done(); err != nil {
					return apisessions.APIClientError(err)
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
			if err := onEvent(event); err != nil {
				return err
			}
		case <-timer.C():
			if !follow {
				return finishStream()
			}
			timer.Reset(idle)
		case <-ctx.Done():
			if interrupted() {
				return apisessions.InterruptedAPIError()
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return cliout.NewExitCodeError(5, ctx.Err())
			}
			return apisessions.APIClientError(ctx.Err())
		}
	}
}
