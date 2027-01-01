package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/log/v2"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/appbatch"
	"github.com/PHPCraftdream/rush/internal/app/apprun"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	clijournal "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/journal"
	cliproc "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/proc"
	runfinish "github.com/PHPCraftdream/rush/internal/serve/cmd/run/finish"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/run/runopts"
	runscope "github.com/PHPCraftdream/rush/internal/serve/cmd/run/scope"
	verifyrows "github.com/PHPCraftdream/rush/internal/serve/cmd/run/verifyrows"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/run/wtree"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
)

var runCmd = &cobra.Command{
	Aliases:     []string{"r"},
	Use:         "run [prompt...]",
	Annotations: map[string]string{cmdkit.ConsentAnnotation: cmdkit.ConsentRefuse},
	Args:        cobra.ArbitraryArgs,
	Short:       "Run a single non-interactive prompt",
	Long:        runLongHelp + "\n\nA stop refusal exits with code 75.",
	Example:     runExample,
	RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		// FIRST, before any slow boot work (config load, MCP init): if all
		// three std streams are redirected (detached orchestrator launch),
		// drop the console so the parent shell's exit can't hard-kill us
		// via CTRL_CLOSE_EVENT. See console_detach_windows.go — this kill
		// is unavoidable from a ctrl handler and has hit runs mid-boot.
		cliproc.MaybeDetachConsole()
		if err := CheckNewWork(cmd); err != nil {
			return err
		}
		var (
			quiet, _       = cmd.Flags().GetBool("quiet")
			verbose, _     = cmd.Flags().GetBool("verbose")
			stream, _      = cmd.Flags().GetBool("stream")
			asJSON, _      = cmd.Flags().GetBool("json")
			timeout, _     = cmd.Flags().GetString("timeout")
			idleTimeout, _ = cmd.Flags().GetString("idle-timeout")
			role, _        = cmd.Flags().GetString("role")
			effort, _      = cmd.Flags().GetString("effort")
			smartModel, _  = cmd.Flags().GetString("model")
			fastModel, _   = cmd.Flags().GetString("fast-model")
			sessionID, _   = cmd.Flags().GetString("session")
			// Fork patch (quota resume B): capture the raw --session flag
			// value before --worktree overwrites sessionID later; the
			// empty-prompt continuation only applies to an explicit flag
			// value that resolved to an existing session.
			requestedSession    = sessionID
			findingsFrom, _     = cmd.Flags().GetString("findings-from")
			failOnReview, _     = cmd.Flags().GetBool("fail-on-review")
			useLast, _          = cmd.Flags().GetBool("continue")
			systemPrompt, _     = cmd.Flags().GetString("system-prompt")
			systemPromptFile, _ = cmd.Flags().GetString("system-prompt-file")
			// Fork patch (orchestrator UX): --format injects a per-turn
			// output-shape hint into the user prompt; --agents controls
			// the sub-agent dispatch policy; --aggregation controls how
			// sub-agent fan-out output reaches the orchestrator. See
			// run_format.go.
			formatFlag, _      = cmd.Flags().GetString("format")
			agentsMode, _      = cmd.Flags().GetString("agents")
			aggregationMode, _ = cmd.Flags().GetString("aggregation")
			maxAgentDepth, _   = cmd.Flags().GetInt("max-agent-depth")
			// Fork patch: batch 8 — timeout extension flags.
			timeoutExtendsOnProgress, _ = cmd.Flags().GetBool("timeout-extends-on-progress")
			timeoutHardCap, _           = cmd.Flags().GetString("timeout-hard-cap")
			// Fork patch: batch 24 — on-finish hook.
			onFinishHook, _ = cmd.Flags().GetString("on-finish")
			// Fork patch: batch 30 — runaway protection.
			maxCostStr, _   = cmd.Flags().GetString("max-cost")
			maxTokensStr, _ = cmd.Flags().GetString("max-tokens")
			// Fork patch (peak-hours bypass): --allow-peak-hours skips the
			// per-provider peak_hours refusal for THIS invocation only.
			//
			// WARNING: this flag must NEVER be added by an orchestrating
			// agent on its own initiative. Only pass --allow-peak-hours when
			// a human operator has explicitly asked, in this specific
			// request, to override peak hours. An agent that adds this flag
			// without an explicit human instruction is violating the
			// operator's intent.
			allowPeakHours, _             = cmd.Flags().GetBool("allow-peak-hours")
			allowReducedReviewerOutput, _ = cmd.Flags().GetBool("reviewer-allow-reduced-output")
			// Fork patch (quota wait): --wait-quota-reset waits out a hard
			// provider quota whose reset instant is known and inside the run's
			// remaining cap, then continues the same session.
			waitQuotaReset, _ = cmd.Flags().GetBool("wait-quota-reset")
			// Fork patch (supervision): opt out of, or retune, the periodic
			// root-session check-in for this invocation.
			noSupervision, _           = cmd.Flags().GetBool("no-supervision")
			supervisionIntervalFlag, _ = cmd.Flags().GetString("supervision-interval")
			jobTimeoutFlag, _          = cmd.Flags().GetString("job-timeout")
			// Fork patch (worktree delegation): --worktree/--base/--branch.
			worktreeSlug, _   = cmd.Flags().GetString("worktree")
			worktreeBase, _   = cmd.Flags().GetString("base")
			worktreeBranch, _ = cmd.Flags().GetString("branch")
			slotWaitFlag, _   = cmd.Flags().GetString("slot-wait")
			worktreeFetch, _  = cmd.Flags().GetBool("fetch")
		)

		if maxAgentDepth < 0 || maxAgentDepth > 32 {
			return fmt.Errorf("--max-agent-depth: must be between 0 and 32")
		}
		verifyCfg, err := verifyrows.FromFlags(cmd)
		if err != nil {
			return err
		}
		scopeCfg, err := runscope.ParseFlags(cmd)
		if err != nil {
			return err
		}
		modelOverrides, err := runModelOverrides(cmd)
		if err != nil {
			return err
		}
		smartModel, fastModel, effort = applyRunModelTargets(modelOverrides)

		modelType, err := runfinish.ValidateRunRole(role)
		if err != nil {
			return err
		}
		roleSmart := modelType == config.SelectedModelTypeSmart

		// Shared run-input flags: --until-review-pass/--max-attempts,
		// repeatable --prompt-file and --system-prompt-include. Read
		// validates everything that can refuse before the run starts.
		runFlags, err := runopts.Read(cmd, role)
		if err != nil {
			return err
		}
		// Effective system prompt: explicit flag/file, else the repo's
		// .rush/system-prompts/default.md, then the includes appended.
		systemPrompt, err = runopts.ResolveSystemPrompt(cmd, systemPrompt, systemPromptFile, runFlags.SystemPromptIncludes, os.Stderr)
		if err != nil {
			return err
		}

		// Fork patch (orchestrator UX): validate --agents up-front so a
		// typo doesn't waste a billed turn. Allowed values mirror the
		// three real policies the user can want.
		var (
			agentsDisable bool
			agentsHint    string
		)
		switch agentsMode {
		case "", "single":
			// New non-interactive default: NO sub-agent fan-out. `rush run`
			// has no UI to surface sub-agent work, and a nested run silently
			// burns time/tokens out of view (and risks recursion). The model
			// should EXECUTE rather than re-delegate. The `agent` and
			// `agentic_fetch` tools are removed from the toolset for this
			// process. Opt back in explicitly with --agents agent-allow or
			// --agents with-agents.
			//
			// NOT an absolute guarantee: shouldBypassSubAgentBan (app.go)
			// restores the `agent` tool anyway when this run is --role smart
			// AND a Worker model is configured — even with --agents single
			// passed explicitly. A configured Worker always means "run this
			// as an orchestrator"; `agentic_fetch` stays stripped either way,
			// since it's an unrelated concern. Explicit user decision — see
			// docs/reviews/2026-08-01-multi-agent-stability-review.md task
			// #203/#209. If a genuine hard guarantee against delegation is
			// needed, don't configure a Worker for the run.
			agentsDisable = true
		case "agent-allow":
			// Explicit opt-in: tools present, no nudge — model decides.
		case "with-agents":
			agentsHint = runfinish.AgentsModePromptHint
		default:
			return fmt.Errorf("--agents: invalid value %q (allowed: single|with-agents|agent-allow)", agentsMode)
		}

		formatHint, err := runfinish.ResolveFormatHint(formatFlag)
		if err != nil {
			return err
		}

		// Fork patch (orchestrator UX): validate --aggregation up-front
		// and append the matching prompt hint to the user prompt below.
		// "" / "summary" = no hint (upstream-default behaviour).
		var aggregationHint string
		switch aggregationMode {
		case "", "summary":
			// no hint
		case "concat":
			aggregationHint = runfinish.AggregationConcatPromptHint
		case "attach":
			aggregationHint = runfinish.AggregationAttachPromptHint
		default:
			return fmt.Errorf("--aggregation: invalid value %q (allowed: summary|concat|attach)", aggregationMode)
		}

		// Parse flexible duration flags.
		timeoutDur, err := parseDurationFlexible(timeout)
		if err != nil {
			return fmt.Errorf("--timeout: %w", err)
		}
		hardCapDur, err := parseDurationFlexible(timeoutHardCap)
		if err != nil {
			return fmt.Errorf("--timeout-hard-cap: %w", err)
		}
		idleTimeoutDur, err := resolveIdleTimeout(idleTimeout)
		if err != nil {
			return fmt.Errorf("--idle-timeout: %w", err)
		}
		supervisionIntervalDur, err := parseDurationFlexible(supervisionIntervalFlag)
		if err != nil {
			return fmt.Errorf("--supervision-interval: %w", err)
		}
		jobTimeoutDur, err := parseJobTimeoutFlag(jobTimeoutFlag)
		if err != nil {
			return fmt.Errorf("--job-timeout: %w", err)
		}

		// Fork patch: batch 30 — parse --max-cost and --max-tokens.
		var maxCost float64
		if maxCostStr != "" {
			maxCost, err = strconv.ParseFloat(maxCostStr, 64)
			if err != nil || !(maxCost > 0) || math.IsInf(maxCost, 0) { // NaN fails every comparison
				return fmt.Errorf("--max-cost: invalid value %q (must be a positive number like 0.50 or 2.00)", maxCostStr)
			}
		}
		var maxTokens int64
		if maxTokensStr != "" {
			maxTokens, err = parseTokenCount(maxTokensStr)
			if err != nil || maxTokens <= 0 {
				return fmt.Errorf("--max-tokens: %w", err)
			}
		}

		// A closed stdout pipe fails the exit flush instead of killing the run
		// (hook and Shutdown still run, R8C-7).
		defer cliproc.KeepBrokenPipeAsError()()

		// Pure flag validation runs before the machine-wide slot gate below:
		// a bad --worktree combo must fail without queueing behind live runs.
		if err := validateRunWorktreeFlags(cmd, worktreeSlug, worktreeBase, worktreeBranch); err != nil {
			return err
		}

		// Fork patch (out/err files): pure --out/--err validation runs
		// before the machine run-slot gate and before any worktree
		// creation, so a refusal changes nothing.
		outFiles, err := wtree.ResolveOutFiles(cmd)
		if err != nil {
			return err
		}
		if err := cmdkit.EarlyProjectConsentGate(cmd); err != nil {
			return err
		}

		ctx, cancel := cliproc.CommandSignalContext(context.Background(), cliproc.CancelSignals()...)
		defer cancel()

		// The machine-wide run-slot gate is acquired after argument validation
		// and before any clock, worktree creation or store touch, so a waiting
		// run holds nothing the running ones need and the wait is not charged
		// to --timeout (the run's clocks start when the slot is granted).
		slotLimit, err := config.ResolveMaxConcurrentRuns()
		if err != nil {
			return err
		}
		slotWaitDur, err := parseSlotWait(slotWaitFlag)
		if err != nil {
			return err
		}
		slotRelease, slotWaitMs, err := acquireRunSlot(ctx, cmd, slotLimit, slotWaitDur, asJSON,
			requestedSession, worktreeSlug, outFiles.Start)
		if err != nil {
			ex := runWorktreeExitFromResult(nil, err)
			outFiles.Finish(requestedSession, ex.reason, ex.code, ex.codeKnown)
			return err
		}
		if slotRelease != nil {
			defer slotRelease()
		}

		// Both run deadlines carry their owned cause through graceful cleanup.
		// Only a process still alive past hardKillGrace is force-killed.
		runSummaryTotal := timeoutDur
		if runSummaryTotal <= 0 {
			runSummaryTotal = resolveDefaultHardTimeout(os.Getenv("RUSH_RUN_DEFAULT_HARD_TIMEOUT"))
		}
		var stopDeadline func()
		ctx, stopDeadline = installRunDeadline(ctx, timeoutDur, runfinish.StopTreesThenExit(clijournal.ExitWithAudit))
		defer stopDeadline()
		deadline, hasDeadline := ctx.Deadline()

		// Fork patch (worktree delegation): --worktree resolves or
		// creates <main>/worktrees/<slug>, chdirs the run into it,
		// defaults --session to the slug, and mirrors completed stdout/stderr
		// into the main checkout's .rush/stdin.
		var wt *runWorktree
		var wtExitRes *app.RunResult // B2: run outcome for the worktree finish site
		if worktreeSlug != "" {
			var err error
			wt, err = prepareRunWorktree(ctx, cmd, worktreeSlug, worktreeBase, worktreeBranch, sessionID, worktreeFetch)
			if err != nil {
				return err
			}
			// Fork patch (B2 result records): pass the observed process
			// outcome into the worktree finish site so an empty-stdout
			// attempt can synthesize an envelope carrying the real
			// exit code/reason.
			defer func() { wt.finishWithExit(runWorktreeExitFromResult(wtExitRes, runErr)) }()
			sessionID = wt.sessionID
		}

		if wt != nil {
			if err := applyRunWorktreeDataDir(cmd, wt.mainRoot, sessionID); err != nil {
				return err
			}
		}

		// Fork patch (out/err files): start the file mirror after the
		// worktree swap so both mirrors nest; the deferred Finish runs
		// before wt.finishWithExit (LIFO), draining the nested pipes in
		// order. Both Start and Finish are nil-safe when neither flag
		// is set; the closure reads runErr/wtExitRes/sessionID at return
		// time.
		if err := outFiles.Start(); err != nil {
			return err
		}
		defer func() {
			ex := runWorktreeExitFromResult(wtExitRes, runErr)
			outFiles.Finish(sessionID, ex.reason, ex.code, ex.codeKnown)
		}()

		// Behind the mirror: a refusal prints the run's result.
		if wt != nil {
			cwd, err := os.Getwd()
			if err != nil {
				return fmt.Errorf("resolve worktree directory: %w", err)
			}
			if err := CheckWorktreeStop(cmd, cwd, dataFlag(cmd)); err != nil {
				return err
			}
		}

		a, err := setupRunApp(cmd, asJSON, sessionID)
		if err != nil {
			return err
		}
		defer a.Shutdown()
		if !a.Config().IsConfigured() {
			return fmt.Errorf("no providers configured - please run 'rush' to set up a provider interactively")
		}
		// Decided once, for all attempts and turns of this run.
		decision, refusal := apprun.ResolveReviewerOutputDecision(a.Config(), app.RunRequest{Stderr: os.Stderr, Overrides: app.RunOverrides{
			ModelRole: modelType, RequestedRole: runfinish.RequestedRunRole(role), SmartModel: smartModel,
			ReviewerAllowReducedOutput: allowReducedReviewerOutput,
		}})
		if refusal != nil {
			return reviewerOutputRefusal(asJSON, refusal)
		}
		if decision == nil {
			decision = &apprun.ReviewerDecision{}
		}

		// Fork patch (quota resume B): true only when the explicit --session
		// id resolved to an existing session below.
		sessionResolved := false
		// resolveSessionID handles the lookup path (exact id / hash prefix).
		// If it fails to find anything we fall through with the raw value:
		// resolveSession's get-or-create branch will create a session
		// whose ID is exactly the user-supplied string.
		if sessionID != "" {
			// Fork patch (quota resume B): sessionResolved records that the
			// explicit --session id matched an EXISTING session (exact id or
			// hash prefix); on failure sessionID stays the raw string and a
			// new session would be created later.
			if sess, err := cmdkit.ResolveSessionID(ctx, a.Sessions, sessionID); err == nil {
				sessionID = sess.ID
				sessionResolved = true
			}
		}
		var configuredTimeoutSummaryLead *int
		if a.Config().Options != nil {
			configuredTimeoutSummaryLead = a.Config().Options.RunTimeoutSummaryLeadSeconds
		}
		timeoutSummaryFlag := cmd.Flags().Lookup("timeout-summary-lead")
		timeoutSummaryLead, err := resolveTimeoutSummaryLead(timeoutSummaryFlag.Value.String(), timeoutSummaryFlag.Changed, os.Getenv(runTimeoutSummaryLeadEnv), configuredTimeoutSummaryLead)
		if err != nil {
			return fmt.Errorf("--timeout-summary-lead: %w", err)
		}
		if hasDeadline {
			if trigger, enabled := timeoutSummaryTrigger(deadline, runSummaryTotal, timeoutSummaryLead); enabled {
				ctx = timeoutsummary.WithTrigger(ctx, trigger)
			}
		}
		// Preserve loaded config when --stall-timeout is omitted; explicit
		// zero is applied as the disabled-policy sentinel.
		if err := applyStallTimeoutFlag(cmd, a.Config().Options); err != nil {
			return fmt.Errorf("--stall-timeout: %w", err)
		}

		// foldRoleModel validates --role and resolves --continue's session;
		// the role model itself resolves live per turn (plan D2).
		smartModel, sessionID, useLast, err = runfinish.FoldRoleModel(ctx, a, a.Config().Models, role, modelType, smartModel, sessionID, useLast)
		if err != nil {
			return err
		}
		// Pin --continue before review-loop cost admission.
		if runFlags.UntilReviewPass && sessionID == "" && useLast {
			last, lastErr := a.Sessions.GetLast(ctx)
			if treestore.IsUnreadable(lastErr) {
				return fmt.Errorf("cannot tell which session is the last: %w", lastErr)
			}
			if lastErr != nil {
				return fmt.Errorf("no sessions found to continue")
			}
			sessionID, useLast = last.ID, false
		}

		if verbose {
			slog.SetDefault(slog.New(log.New(os.Stderr)))
		}

		prompt, stdinWarning, err := readRunPrompt(ctx, strings.Join(args, " "), runFlags.PromptFileText, os.Stderr, maybePrependStdinContext)
		if err != nil {
			slog.Error("Failed to read from stdin", "error", err)
			return err
		}
		if prompt == "" {
			// Fork patch (quota resume B): `rush run --session <existing id>`
			// with no prompt text continues the unfinished turn with the
			// built-in continuation prompt; an unknown or absent session id
			// keeps today's error.
			// The session of --worktree defaults to the slug and counts too.
			if sessionResolved && (requestedSession != "" || worktreeSlug != "") {
				prompt = apprun.ContinueUnfinishedPrompt
				fmt.Fprintf(os.Stderr, "rush run: no prompt given; continuing session %s with the built-in continuation\n", sessionID)
			} else {
				return noPromptError(role, resumePlace(cmd, worktreeSlug), requestedSession)
			}
		}

		// Fork patch (orchestrator UX): append the format/agents/
		// aggregation hints AFTER stdin read so the user's prompt
		// content stays at the top of the model's context (attention
		// favours the start).
		prompt = runfinish.ComposeUserPrompt(prompt, formatHint, agentsHint, aggregationHint)

		// Fork patch: --findings-from appends another run's review
		// findings (verdict, review, warnings) after the user's prompt;
		// a missing or invalid envelope aborts before the run starts.
		prompt, err = runfinish.ApplyFindingsFrom(prompt, findingsFrom)
		if err != nil {
			return err
		}

		if stream && asJSON {
			return fmt.Errorf("--stream and --json are mutually exclusive")
		}
		mode := app.RunModeTerse
		switch {
		case asJSON:
			mode = app.RunModeJSON
		case stream:
			mode = app.RunModeStream
		}
		// JSON mode forces quiet (hide spinner) so the spinner glyphs don't
		// leak into stdout. The summary line on stderr we still emit.
		hideSpinner := quiet || verbose || asJSON
		overrides := app.RunOverrides{
			SmartModel:                  smartModel,
			FastModel:                   fastModel,
			FastReasoningEffort:         modelOverrides.FastReasoningEffort,
			SystemPrompt:                systemPrompt,
			ReasoningEffort:             effort,
			RoleSmart:                   roleSmart,
			RequestedRole:               runfinish.RequestedRunRole(role),
			ModelRole:                   modelType,
			ResumePlace:                 resumePlace(cmd, worktreeSlug),
			DisableSubAgents:            agentsDisable,
			MaxAgentDepth:               &maxAgentDepth,
			StripJSONFences:             formatFlag == "json" || strings.HasPrefix(formatFlag, "json-schema:"),
			AggregationMode:             aggregationMode,
			TimeoutExtendsOnProgress:    timeoutExtendsOnProgress, // Fork patch: batch 8
			TimeoutHardCap:              hardCapDur,               // Fork patch: batch 8
			OnFinishHook:                onFinishHook,             // Fork patch: batch 24
			MaxCost:                     maxCost,                  // Fork patch: batch 30
			MaxTokens:                   maxTokens,                // Fork patch: batch 30
			Timeout:                     timeoutDur,               // Fork patch: operator UX (budget display)
			IdleTimeout:                 idleTimeoutDur,           // Fork patch: inactivity backstop
			AllowPeakHours:              allowPeakHours,           // Fork patch: peak-hours bypass
			WaitQuotaReset:              waitQuotaReset,           // Fork patch: quota wait
			NoSupervision:               noSupervision,            // Fork patch: supervision opt-out
			SupervisionInterval:         supervisionIntervalDur,   // Fork patch: supervision interval override
			BackgroundJobDefaultTimeout: jobTimeoutDur,            // Fork patch: default background-job deadline
			Origin:                      message.OriginCLI,        // Fork patch: entry-channel origin
			SlotWaitMs:                  slotWaitMs,
			StdinWarning:                stdinWarning,
			Verify:                      verifyCfg, // Fork patch (verify)
			WriteScope:                  scopeCfg.Scope,
			WriteDeny:                   scopeCfg.Deny,
			ScopeRevert:                 scopeCfg.Revert,
			ReviewerDecision:            decision,
		}
		if wt != nil {
			overrides.CopiedFiles = wt.copiedFiles
		}
		if err := applyReportRetryOverride(cmd, &overrides); err != nil {
			return err
		}
		// The CLI calls the App's RunNonInteractive directly: the sdk
		// facade no longer re-exports an internal *app.App wrapper in
		// its public API (sdk.Wrap and sdk.Client.RunNonInteractive
		// were removed as internal-only seams).
		// Fork patch (finalization gate): with options.finalization.enabled
		// the terminal stdout is buffered and flushed once after the owner's
		// finalization record seals; flag off keeps the legacy path.
		passHook := ""
		if runFlags.UntilReviewPass {
			passHook, overrides.OnFinishHook = overrides.OnFinishHook, ""
		}
		res, runErr := runfinish.RunGatedNonInteractive(ctx, a.Config().Options.AgentFinalizationEnabled(),
			a.FinalizationTerminalGate, sessionID, cmd.OutOrStdout(),
			func(out io.Writer) (*app.RunResult, error) {
				return runWithFinalStopCheck(cmd, a.Config().Options.DataDirectory, lateStopSeam, func() (*app.RunResult, error) {
					if !runFlags.UntilReviewPass {
						return a.RunNonInteractiveWithResult(ctx, out, prompt, overrides, hideSpinner, mode, sessionID, useLast)
					}
					return runopts.RunUntilPass(ctx, runopts.PassConfig{Output: out, Mode: mode, Prompt: prompt, SessionID: sessionID, UseLast: useLast, Role: role, ResumePlace: overrides.ResumePlace, MaxAttempts: runFlags.MaxAttempts, MaxCost: overrides.MaxCost, MaxTokens: overrides.MaxTokens, Overrides: &overrides, Hook: passHook, Canceled: runopts.TakeCancel(a.Sessions), Spent: func(c context.Context, id string) (float64, bool) {
						spent, spendErr := a.Sessions.SubtreeBudget(c, id)
						return spent, spendErr == nil
					}, StopCheck: func() error { return checkQuietStop(cmd, a.Config().Options.DataDirectory) }, Run: func(c context.Context, w io.Writer, p, id string, ul bool, m app.RunMode) (*app.RunResult, error) {
						return a.RunNonInteractiveWithResult(c, w, p, overrides, hideSpinner, m, id, ul)
					}})
				})
			})
		wtExitRes = res
		if res != nil && res.ExitReason == "stopped" && res.Error != "" {
			var refused StopError
			if errors.As(runErr, &refused) {
				return refused
			}
			return StopError{Message: res.Error}
		}
		var stoppedErr *toolwrap.ErrStopped
		if errors.As(runErr, &stoppedErr) {
			return StopError{Message: stoppedErr.Error()}
		}
		// A run that itself failed keeps its own error exit code.
		if runErr == nil {
			return runfinish.ResultExitError(res, failOnReview)
		}
		return runErr
	},
}

// applyStallTimeoutFlag routes the actual Cobra flag state through the shared
// appbatch resolver, preserving config unless the flag was explicitly set.
func applyStallTimeoutFlag(cmd *cobra.Command, opts *config.Options) error {
	stallTimeout, err := cmd.Flags().GetDuration("stall-timeout")
	if err != nil {
		return err
	}
	return appbatch.ApplyTurnStallTimeoutFlag(opts, stallTimeout, cmd.Flags().Changed("stall-timeout"))
}

// applyReportRetryOverride validates and applies the parsed CLI flag to the run options.
func applyReportRetryOverride(cmd *cobra.Command, overrides *app.RunOverrides) error {
	retries, err := cmd.Flags().GetInt("report-retry")
	if err != nil {
		return err
	}
	if retries < 0 {
		return fmt.Errorf("--report-retry: must be zero or greater")
	}
	overrides.ReportRetries = retries
	return nil
}

// NewRunCmd returns the rush runCmd command tree, registering its flags and children
// exactly once (former package init body; lane K2 of the sprint0 cmd split
// removed package init registration). The command object itself is a package
// var that only this constructor mutates.
var newRunCmdOnce sync.Once

func NewRunCmd() *cobra.Command {
	newRunCmdOnce.Do(func() {
		runscope.Register(runCmd)
		// A failed/incomplete run returns an error to drive a non-zero exit code
		// (see app.RunNonInteractive / runIncompleteError). That is a runtime
		// outcome, not a usage mistake — don't dump the (very long) help text on
		// it. The concise error still prints to stderr.
		runCmd.SilenceUsage = true
		runCmd.Flags().BoolP("quiet", "q", false, "Hide spinner")
		runCmd.Flags().BoolP("verbose", "v", false, "Show logs")
		runCmd.Flags().String("role", "", "REQUIRED. Built-in model slot smart|fast|worker|reviewer, or an exact configured custom role name.")
		runCmd.Flags().String("effort", "", "Reasoning effort for this turn: low|medium|high. Applies to whichever slot --role picked. Not persisted by rush run.")
		runCmd.Flags().Bool("stream", false, "Stream every assistant token to stdout. Default is terse: tool-call names on stderr + final answer on stdout.")
		runCmd.Flags().Bool("json", false, "Emit one JSON object on stdout summarising the run (session_id, final_text, tool_calls, usage, duration, exit_reason). Mutually exclusive with --stream.")
		runCmd.Flags().String("timeout", "0", "Abort the whole run after this total wall-clock duration (e.g. 30s, 5m, 900 — plain number = seconds), including active work and waits. On deadline Rush requests graceful cancellation; if the process remains alive 60s later, the hard backstop force-exits it. Default 0 means no explicit deadline, but a 6h total default cap still applies; streaming progress does not reset it. RUSH_RUN_DEFAULT_HARD_TIMEOUT overrides that cap. See --idle-timeout for the separate inactivity backstop.")
		runCmd.Flags().String("timeout-summary-lead", defaultTimeoutSummaryLead.String(), "Request one final summary before total timeout (e.g. 30s, 5m, 300 — plain number = seconds), capped at 10% of total; positive values under 1m are valid. 0 disables. RUSH_RUN_TIMEOUT_SUMMARY_LEAD overrides the config value when this flag is not set; otherwise options.run_timeout_summary_lead_seconds supplies the value (omission defaults to 5m; explicit 0 disables). Shared across review retries.")
		runCmd.Flags().String("idle-timeout", "", "End the run at the first silence of this length during a turn (no streamed output, no tool call/result; a running tool counts as activity). Not needed as a safety net: without it a silent provider request is cancelled after options.stream_idle_timeout_seconds (default 10m) and sent again up to options.stream_stall_retries times (default 2), and only then does the run end. e.g. 5m, 900; 0 waits without a limit.")
		runCmd.Flags().Duration("stall-timeout", 30*60*time.Second, "Abort a turn that has made no durable progress (tool call/result, step finish, checkpoint) for this long (turn-stall abort policy). Default 30m unless configured; explicitly pass 0 to disable the abort and its stall retries.")
		runCmd.Flags().StringP("model", "m", "", "Model to use. Accepts 'model' or 'provider/model' to disambiguate models with the same name across providers; append @low|medium|high to set reasoning effort")
		runCmd.Flags().String("fast-model", "", "Fast model to use. Append @low|medium|high to set reasoning effort; if not provided, uses the default fast model for the provider")
		runCmd.Flags().StringP("session", "s", "", "Session ID to continue OR create. If a session with this id exists it is continued; otherwise a new one is created with this id. Accepts a hash prefix for existing sessions only.")
		runCmd.Flags().String("findings-from", "", "Append a 'Findings from previous review' block (review verdict, review text, warnings) read from another run's envelope to this run's prompt. Value: a session id (resolves <main-checkout>/.rush/stdin/<id>.out, the file 'rush run --worktree' writes; see 'rush result') or a path to an envelope file. Missing or invalid envelope fails the run BEFORE it starts. Example: rush run --role smart --session fix-2 --findings-from fix-1 \"fix every finding\"")
		runCmd.Flags().Bool("fail-on-review", false, "Exit with code 3 when this run's automatic reviewer verdict is \"fail\", and with code 4 when the review gave no usable verdict (error, unparsed, unverified). pass and pass_with_notes stay 0; a run with no reviewer pass keeps 0; a run that itself failed keeps its own exit code (1/124). The stdout envelope is unchanged — only the process exit code is affected. Read the review afterwards with 'rush result <session> --review'.")
		runCmd.Flags().Int("report-retry", 1, "Number of fresh report-composition turns after an empty final answer from a non-replayable provider stream failure (0 disables recovery).")
		runCmd.Flags().BoolP("continue", "C", false, "Continue the most recent session")
		runCmd.Flags().String("system-prompt", "", "Override the session's system prompt with this string (persisted on the session)")
		runCmd.Flags().String("system-prompt-file", "", "Read the system prompt from this file (mutually exclusive with --system-prompt)")
		// Fork patch (orchestrator UX): per-turn output-shape and sub-agent
		// policy. Neither persists on the session.
		runCmd.Flags().String("format", "", "Per-turn output-shape hint appended to the user prompt. Presets: 'json' (final answer must be a single JSON value, no fences, no prose) | 'json-schema:<file>' (json + conform to this schema) | '@<file>' (use file contents verbatim as the hint) | any other text (used as a freeform 'Output format:' instruction). With --json or --format json, the envelope's final_text is also post-processed to strip ```json fences and prose preamble; the original is preserved in assistant_notes.")
		runCmd.Flags().String("agents", "", "Sub-agent dispatch policy for this run. Default (unset) = NO sub-agents: the `agent`/`agentic_fetch` tools are removed from the toolset for this non-interactive process (no UI to surface sub-agent work; a nested run burns tokens out of view). 'single' (same — explicit) | 'agent-allow' (opt in: tools present, model decides) | 'with-agents' (opt in + nudge the model to fan out). NOT an absolute guarantee: if --role smart is used AND a Worker model is configured, the `agent` tool is restored regardless of 'single' — a configured Worker always means orchestrator mode. `agentic_fetch` stays stripped either way.")
		runCmd.Flags().Int("max-agent-depth", 2, "Maximum remaining agent delegation edges (0..32). Default 2.")
		runCmd.Flags().String("aggregation", "", "How sub-agent fan-out output reaches the orchestrator. 'summary' (default — parent composes a wrap-up, sub-agent detail lives in DB only) | 'concat' (prompt-nudge: parent includes each sub-agent reply verbatim in final_text) | 'attach' (collect each sub-agent's last assistant text into envelope.sub_agent_outputs; final_text becomes a brief wrap-up). An always-on reduction-loss warning fires regardless when parent collapses sub-agent outputs to <40% of their combined size.")
		// Fork patch: batch 8 — timeout extension flags.
		runCmd.Flags().Bool("timeout-extends-on-progress", false, "Reset the per-turn stream watchdog deadline every time streaming progress occurs. Does not extend the total --timeout/default-cap run deadline. Default: false (static watchdog deadline).")
		runCmd.Flags().String("timeout-hard-cap", "0", "Maximum wall-clock time the stream watchdog allows even with --timeout-extends-on-progress (e.g. 30s, 5m, 900 — plain number = seconds); watchdog-only, separate from the total run deadline. Default: 0 (no cap).")
		// Fork patch: batch 24 — on-finish hook.
		runCmd.Flags().String("on-finish", "", "Shell command to execute after the run completes. Environment variables: RUSH_SESSION_ID, RUSH_EXIT_REASON, RUSH_COST_USD, RUSH_TOKENS, RUSH_DURATION_SEC. Hook errors are printed to stderr but don't affect exit code.")
		// Fork patch: batch 30 — runaway protection.
		runCmd.Flags().String("max-cost", "", "Abort the run if total cost (USD) exceeds this value. e.g. 0.50, 2.00")
		runCmd.Flags().String("max-tokens", "", "Abort the run if total prompt+completion tokens exceed this value. e.g. 100k, 1M, 500000")
		// Fork patch: MCP servers default to OFF in CLI mode (see mcpAppOptions
		// in root.go) unless mcp.<id>.enabled_in_cli=true; this is the one-off
		// escape hatch for a run that needs a server rush would otherwise skip.
		runCmd.Flags().Bool("all-mcp", false, `Force-start every configured, non-disabled MCP server for this run, ignoring each server's enabled_in_cli setting. Does not affect interactive TUI/web sessions, which always start every non-disabled server regardless of this flag.`)
		// Fork patch (peak-hours bypass): --allow-peak-hours skips the per-provider
		// peak_hours refusal for THIS invocation only. There is intentionally NO
		// config-level "always allow" equivalent — the whole point is a conscious
		// one-off override.
		//
		// WARNING: this flag must NEVER be added by an orchestrating agent on its
		// own initiative. Only pass --allow-peak-hours when a human operator has
		// explicitly asked, in this specific request, to override peak hours. An
		// agent that adds this flag without an explicit human instruction is
		// violating the operator's intent.
		runCmd.Flags().Bool("allow-peak-hours", false, `Bypass the per-provider peak_hours refusal for this single invocation only. WARNING: this flag must NEVER be added by an orchestrating agent on its own initiative — only pass it when a human operator has explicitly asked, in this specific request, to override peak hours. An agent that adds this flag without an explicit human instruction is violating the operator's intent. There is no persistent config-level equivalent; the override is conscious and one-off by design.`)
		runCmd.Flags().Bool("wait-quota-reset", false, "When a hard provider quota hits and its reset instant is known and inside the run's remaining total cap, wait it out with no provider calls and continue the same session with a fixed continuation prompt, instead of exiting provider_limit.")
		runCmd.Flags().Bool("reviewer-allow-reduced-output", false, "Allow reviewer output to be reduced to the selected model's catalog maximum when models.reviewer.max_tokens exceeds it. The run envelope records reviewer_output_reduced=true.")
		runCmd.Flags().Bool("no-supervision", false, "Disable the periodic root-session supervision check-in for this run (default on, fires after 5m of chat silence while background jobs/delegations are still open; never fires with no open work or mid-turn).")
		runCmd.Flags().String("supervision-interval", "", "Override the supervision check-in's initial/reset silence interval (e.g. 10m, 600 — plain number = seconds). Empty = config's supervision_interval_minutes or the built-in 5m default.")
		runCmd.Flags().String("job-timeout", "", "Default wall-clock deadline for background bash/run_command jobs that pass no explicit timeout (e.g. 2m, 90s — plain number = seconds). Empty = safe default wall 30m plus a 10m idle guard terminating a job with no output AND no process-tree CPU/IO progress; 0, 0s or off disables both limits; an explicit wall overrides the wall only and keeps the idle guard (config's background_job_default_timeout_seconds and background_job_idle_timeout_seconds can also set them; 0 or negative = off; no new flag). A per-call timeout always wins.")
		// Fork patch (worktree delegation): run inside an isolated git
		// worktree created/reused under the main checkout's worktrees/
		// directory. See run_worktree.go.
		runCmd.Flags().String("worktree", "", "Resolve or create the git worktree <main>/worktrees/<slug>, run there, default --session to the slug, and mirror stdout/stderr into <main>/.rush/stdin/<session>.{out,err}. Incompatible with --cwd. Manage with `rush worktree list` / `rush worktree remove <slug>`.")
		runCmd.Flags().Bool("isolated-store", false, "With --worktree: use an isolated session store under <main>/.rush/agent-dbs/<session>/.rush unless --data-dir is explicitly set.")
		runCmd.Flags().String("base", "", "With --worktree: the ref the worktree's branch is created from (default: options.worktree.default_base, or the main checkout's HEAD when unset). An unresolvable options.worktree.default_base refuses the run instead of falling back; when the base used lags or is not contained in its locally known upstream, a stderr warning names how far and the fix (no network). Ignored when the branch already exists. Requires --worktree.")
		runCmd.Flags().Bool("fetch", false, "Fetch the remote of the resolved --worktree base before creating a new branch; the base ref itself is unchanged (default remains the main checkout's HEAD when no --base/default_base is set). Never fetches when the branch already exists. Requires --worktree.")
		runCmd.Flags().String("branch", "", "With --worktree: the branch the worktree uses, created when missing (default: the slug). Required to match when reusing a worktree that sits on a different branch. Requires --worktree.")
		verifyrows.RegisterFlags(runCmd)
		// Fork patch (out/err files): mirror stdout/stderr into named files
		// without shell redirection. See wtree/run_outfile_mirror.go.
		runCmd.Flags().String("out", "", "Mirror stdout into this file WITHOUT shell redirection. Created/truncated by rush and written live as output is produced (tail -f works). Relative paths resolve against the invocation cwd; the parent directory must exist (the run is refused before it starts otherwise). Previous content is archived as <name>.<stamp><ext> before truncation. If the run's stdout is empty, the file is replaced by a synthesized envelope {exit_reason, exit_code, stderr_tail, session_id, synthesized}. --out and --err may not name the same file. Works with or without --worktree (with --worktree both these files and <main>/.rush/stdin/<session>.{out,err} are written); without --worktree this replaces '> file' shell redirection. Does not affect the process exit code.")
		runCmd.Flags().String("err", "", "Mirror stderr into this file live (written as output is produced, so tail -f works), with the same truncation, relative-path, parent-directory and same-file rules as --out. --err alone never synthesizes an envelope; when only --out is set, stderr is still observed to fill the synthesized envelope's stderr_tail.")
		runCmd.MarkFlagsMutuallyExclusive("session", "continue")
		runCmd.Flags().String("slot-wait", "4h", "Maximum wait for a machine-wide run slot when options.max_concurrent_runs (or RUSH_MAX_RUNS) sets a ceiling, e.g. 4h, 30m, 90 (bare number = minutes), 0 = no bound. The wait is NOT counted in --timeout: the run's clocks start when the slot is granted. Default 4h.")
		runCmd.MarkFlagsMutuallyExclusive("system-prompt", "system-prompt-file")
		runCmd.MarkFlagsMutuallyExclusive("stream", "json")
		runopts.Register(runCmd)
	})
	return cmdkit.DeepFreshCmd(runCmd)
}

var errIdleStdin = errors.New("idle stdin pipe")

const stdinReadGraceDefault = 3 * time.Second

func installRunDeadline(ctx context.Context, timeoutDur time.Duration, exit func(int)) (context.Context, func()) {
	return runfinish.InstallRunDeadline(ctx, timeoutDur,
		resolveDefaultHardTimeout(os.Getenv("RUSH_RUN_DEFAULT_HARD_TIMEOUT")),
		runfinish.HardKillGrace, os.Stderr, exit)
}

func readRunPrompt(ctx context.Context, args, files string, stderr io.Writer, read func(context.Context, string, time.Duration) (string, error)) (string, string, error) {
	stdin, err := read(ctx, args, stdinReadGraceDefault)
	if err != nil {
		if errors.Is(err, errIdleStdin) && (args != "" || files != "") {
			warning := "rush run: stdin pipe ignored after 3s with no data"
			fmt.Fprintln(stderr, warning)
			return runopts.JoinPromptFiles(files, args), warning, nil
		}
		return "", "", err
	}
	return runopts.JoinPromptFiles(files, stdin), "", nil
}

func MaybePrependStdin(prompt string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), resolveDefaultHardTimeout(os.Getenv("RUSH_RUN_DEFAULT_HARD_TIMEOUT")))
	defer cancel()
	return maybePrependStdinContext(ctx, prompt, stdinReadGraceDefault)
}

func maybePrependStdinContext(ctx context.Context, prompt string, grace time.Duration) (string, error) {
	info, err := os.Stdin.Stat()
	if err != nil {
		return prompt, err
	}
	if term.IsTerminal(os.Stdin.Fd()) {
		return prompt, nil
	}
	if info.Mode().IsRegular() {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return prompt, err
		}
		if len(data) == 0 {
			return prompt, nil
		}
		return string(data) + "\n\n" + prompt, nil
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return prompt, nil
	}
	return readStdinPipe(ctx, os.Stdin, prompt, grace)
}

func readStdinPipe(ctx context.Context, r io.Reader, prompt string, grace time.Duration) (string, error) {
	type readResult struct {
		data []byte
		err  error
	}
	chunks := make(chan readResult)
	done := make(chan struct{})
	defer close(done)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				select {
				case chunks <- readResult{data: chunk}:
				case <-done:
					return
				}
			}
			if err != nil {
				select {
				case chunks <- readResult{err: err}:
				case <-done:
				}
				return
			}
		}
	}()

	var timeout <-chan time.Time
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		timeout = timer.C
	}
	var data []byte
	for {
		select {
		case <-ctx.Done():
			return prompt, ctx.Err()
		case <-timeout:
			return prompt, fmt.Errorf("stdin pipe produced no data within %s: %w", grace, errIdleStdin)
		case result := <-chunks:
			if result.err != nil {
				if result.err == io.EOF {
					if len(data) == 0 {
						return prompt, nil
					}
					return string(data) + "\n\n" + prompt, nil
				}
				return prompt, result.err
			}
			data = append(data, result.data...)
			timeout = nil
		}
	}
}
