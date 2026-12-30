package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// checkRunOutput mirrors the output summary of a check run.
type checkRunOutput struct {
	AnnotationsCount *int `json:"annotations_count"`
}

// checkRun mirrors GitHub's check-run object.
type checkRun struct {
	ID         int64          `json:"id"`
	Name       string         `json:"name"`
	Status     string         `json:"status"`
	Conclusion string         `json:"conclusion"`
	HeadSHA    string         `json:"head_sha"`
	HTMLURL    string         `json:"html_url"`
	DetailsURL string         `json:"details_url"`
	Output     checkRunOutput `json:"output"`
}

// checkRunsResponse mirrors the check-runs list payload.
type checkRunsResponse struct {
	TotalCount int        `json:"total_count"`
	CheckRuns  []checkRun `json:"check_runs"`
}

// ghJob is the part of an Actions job detail payload that is used here.
type ghJob struct {
	RunID int64 `json:"run_id"`
}

// ghAnnotation mirrors one check-run annotation.
type ghAnnotation struct {
	Path       string `json:"path"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	RawDetails string `json:"raw_details"`
}

// url returns the best available link for the check run.
func (c checkRun) url() string {
	if c.HTMLURL != "" {
		return c.HTMLURL
	}
	return c.DetailsURL
}

// isNotAcquired reports whether GitHub itself says that no runner took the
// cancelled job. A job without a runner proves nothing: a run that a person
// cancelled in the queue looks the same.
func isNotAcquired(conclusion string, annotations []ghAnnotation) bool {
	if !isCancelled(conclusion) {
		return false
	}
	for _, a := range annotations {
		message := strings.ToLower(strings.Join(strings.Fields(a.Message), " "))
		if strings.HasPrefix(message, "the job was not acquired by runner") {
			return true
		}
	}
	return false
}

func isCancelled(conclusion string) bool {
	return strings.EqualFold(strings.TrimSpace(conclusion), "cancelled")
}

// jobClassification caches how one cancelled check run was classified.
type jobClassification struct {
	checked     bool
	notAcquired bool
	runID       int64
	cancelledBy string
}

// waiter drives the rate-limited polling loop.
type waiter struct {
	opts    waitOptions
	rt      waitRuntime
	stderr  io.Writer
	target  parsedTarget
	headSHA string

	allowFail map[string]bool

	etag      string
	checks    []checkRun
	hasChecks bool

	pollCount   int
	polledOK    bool // at least one poll succeeded
	pollFails   int  // consecutive failed polls
	lastRequest time.Time

	jobCache       map[int64]jobClassification
	rerunAttempted map[int64]bool
	skipReported   map[string]bool
	rerunCount     int
	reruns         []rerunRecord
}

// isTerminalStatus reports whether a check-run status is terminal.
func isTerminalStatus(status string) bool {
	return strings.ToLower(strings.TrimSpace(status)) == "completed"
}

// allCompleted reports whether every check run is terminal; zero runs is not.
func allCompleted(checks []checkRun) bool {
	if len(checks) == 0 {
		return false
	}
	for _, c := range checks {
		if !isTerminalStatus(c.Status) {
			return false
		}
	}
	return true
}

// sortedCheckRuns returns a stable name/id-sorted copy.
func sortedCheckRuns(in []checkRun) []checkRun {
	out := make([]checkRun, len(in))
	copy(out, in)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// writeProgress prints exactly one progress line per poll to stderr.
func (w *waiter) writeProgress(notModified bool) {
	if notModified {
		fmt.Fprintf(w.stderr, "poll %d: not modified (304, ETag matched); %d check runs: %d completed, %d pending\n",
			w.pollCount, len(w.checks), countCompleted(w.checks), len(w.checks)-countCompleted(w.checks))
		return
	}
	if len(w.checks) == 0 {
		fmt.Fprintf(w.stderr, "poll %d: 0 check runs (waiting for checks to appear)\n", w.pollCount)
		return
	}
	fmt.Fprintf(w.stderr, "poll %d: %d check runs: %d completed, %d pending\n",
		w.pollCount, len(w.checks), countCompleted(w.checks), len(w.checks)-countCompleted(w.checks))
}

// countCompleted counts terminal check runs.
func countCompleted(checks []checkRun) int {
	n := 0
	for _, c := range checks {
		if isTerminalStatus(c.Status) {
			n++
		}
	}
	return n
}

// sleepUntil sleeps until the given instant, honouring cancellation.
func (w *waiter) sleepUntil(ctx context.Context, until time.Time) error {
	d := until.Sub(w.rt.now())
	if d <= 0 {
		return nil
	}
	if err := w.rt.sleep(ctx, d); err != nil {
		return fmt.Errorf("waiting between polls: %w", err)
	}
	return nil
}

// pollOnce issues one conditional check-runs request (plus rare overflow pages).
func (w *waiter) pollOnce(ctx context.Context) (notModified bool, err error) {
	endpoint := fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=%d&page=1", repoAPIRoot(w.opts.repo), w.headSHA, ghCheckRunsPerPage)
	args := []string{"api", "-i"}
	if w.etag != "" {
		args = append(args, "-H", "If-None-Match: "+w.etag)
	}
	args = append(args, "-H", "Accept: "+ghAcceptJSON, endpoint)
	out, err := runGh(ctx, args...)
	if err != nil {
		return false, err
	}
	resp, perr := parseGhInclude(out.stdout)
	if perr == nil && resp.status == 304 {
		if !w.hasChecks {
			return false, fmt.Errorf("gh api %s returned HTTP 304 before any successful response", endpoint)
		}
		if resp.etag != "" {
			w.etag = resp.etag
		}
		return true, nil
	}
	if out.code != 0 && stderrIsNotModified(out) {
		if !w.hasChecks {
			return false, fmt.Errorf("gh api %s returned HTTP 304 before any successful response", endpoint)
		}
		return true, nil
	}
	if out.code != 0 {
		return false, fmt.Errorf("polling check runs for %s: %s", w.headSHA, describeGhFailure(args, out))
	}
	if perr != nil {
		return false, fmt.Errorf("parsing gh api output for %s: %w", endpoint, perr)
	}
	if resp.status != 200 {
		return false, fmt.Errorf("gh api %s returned HTTP %d: %s", endpoint, resp.status, strings.TrimSpace(resp.body))
	}
	var page checkRunsResponse
	if err := json.Unmarshal([]byte(resp.body), &page); err != nil {
		return false, fmt.Errorf("decoding check-runs response for %s: %w", w.headSHA, err)
	}
	checks := page.CheckRuns
	if page.TotalCount > len(checks) {
		for pageNo := 2; len(checks) < page.TotalCount && pageNo <= 100; pageNo++ {
			pageEndpoint := fmt.Sprintf("repos/%s/commits/%s/check-runs?per_page=%d&page=%d", repoAPIRoot(w.opts.repo), w.headSHA, ghCheckRunsPerPage, pageNo)
			pageArgs := []string{"api", "-H", "Accept: " + ghAcceptJSON, pageEndpoint}
			pageOut, runErr := runGh(ctx, pageArgs...)
			if runErr != nil {
				return false, runErr
			}
			if pageOut.code != 0 {
				return false, fmt.Errorf("fetching check runs page %d for %s: %s", pageNo, w.headSHA, describeGhFailure(pageArgs, pageOut))
			}
			var more checkRunsResponse
			if err := json.Unmarshal([]byte(strings.TrimSpace(pageOut.stdout)), &more); err != nil {
				return false, fmt.Errorf("decoding check-runs page %d response for %s: %w", pageNo, w.headSHA, err)
			}
			if len(more.CheckRuns) == 0 {
				break
			}
			checks = append(checks, more.CheckRuns...)
		}
	}
	w.checks = checks
	w.hasChecks = true
	w.etag = resp.etag
	return false, nil
}

// classifyCancelled reads why each cancelled job of this attempt ended. A person's
// cancellation, or annotations that cannot be read, on any job of a run decides
// about the whole run.
func (w *waiter) classifyCancelled(ctx context.Context) error {
	w.jobCache = make(map[int64]jobClassification)
	cancelledRuns := make(map[int64]bool)
	actors := make(map[int64]string)
	unreadable := make(map[int64]bool)
	for _, c := range w.checks {
		if !isCancelled(c.Conclusion) {
			continue
		}
		var warnings []string
		runID, warning, err := w.readRunID(ctx, c)
		if err != nil {
			return err
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
		annotations, warning, err := w.readAnnotations(ctx, c.ID)
		if err != nil {
			return err
		}
		if warning != "" {
			warnings = append(warnings, warning)
			unreadable[runID] = true
		}
		actor := cancelledBy(annotations)
		if actor != "" {
			actors[runID] = actor
		}
		cancelledRuns[runID] = true
		w.jobCache[c.ID] = jobClassification{
			checked: true, runID: runID, cancelledBy: actor,
			notAcquired: actor == "" && isNotAcquired(c.Conclusion, annotations),
		}
		if len(warnings) > 0 {
			fmt.Fprintf(w.stderr, "warning: cancelled check run %q (id %d) details could not be read (%s)\n",
				c.Name, c.ID, strings.Join(warnings, "; "))
		}
	}
	for _, c := range w.checks {
		runID := actionsRunID(c.url())
		if isCancelled(c.Conclusion) || runID == 0 || !cancelledRuns[runID] ||
			(c.Output.AnnotationsCount != nil && *c.Output.AnnotationsCount == 0) {
			continue
		}
		annotations, warning, err := w.readAnnotations(ctx, c.ID)
		if err != nil {
			return err
		}
		if warning != "" {
			unreadable[runID] = true
			fmt.Fprintf(w.stderr, "warning: annotations of check run %q (id %d) could not be read (%s)\n", c.Name, c.ID, warning)
		}
		if actor := cancelledBy(annotations); actor != "" {
			actors[runID] = actor
		}
	}
	for id, class := range w.jobCache {
		if class.runID == 0 {
			continue // no known run: the job speaks only for itself
		}
		if actor := actors[class.runID]; actor != "" {
			class.cancelledBy = actor
		}
		class.notAcquired = class.notAcquired && class.cancelledBy == "" && !unreadable[class.runID]
		w.jobCache[id] = class
	}
	return nil
}

// readRunID returns the workflow run of a check run, 0 when it is not known.
func (w *waiter) readRunID(ctx context.Context, c checkRun) (int64, string, error) {
	fallback := actionsRunID(c.url())
	endpoint := fmt.Sprintf("repos/%s/actions/jobs/%d", repoAPIRoot(w.opts.repo), c.ID)
	out, err := runGh(ctx, "api", endpoint)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", fmt.Errorf("fetching job detail for check run %d: %w", c.ID, err)
		}
		return fallback, err.Error(), nil
	}
	if out.code != 0 {
		if looksLikeNotFound(out) {
			return fallback, "", nil
		}
		return fallback, describeGhFailure([]string{"api", endpoint}, out), nil
	}
	var job ghJob
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.stdout)), &job); err != nil {
		return fallback, fmt.Sprintf("job detail decode: %v", err), nil
	}
	if job.RunID == 0 {
		return fallback, "", nil
	}
	return job.RunID, "", nil
}

// readAnnotations returns all annotations, or a warning when they cannot be read.
func (w *waiter) readAnnotations(ctx context.Context, id int64) ([]ghAnnotation, string, error) {
	endpoint := fmt.Sprintf("repos/%s/check-runs/%d/annotations", repoAPIRoot(w.opts.repo), id)
	var annotations []ghAnnotation
	for page := 1; ; page++ {
		pageEndpoint := endpoint
		if page > 1 {
			pageEndpoint = fmt.Sprintf("%s?page=%d", endpoint, page)
		}
		out, err := runGh(ctx, "api", pageEndpoint)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", fmt.Errorf("fetching annotations for check run %d: %w", id, err)
			}
			return nil, err.Error(), nil
		}
		if out.code != 0 {
			return nil, describeGhFailure([]string{"api", pageEndpoint}, out), nil
		}
		var pageAnnotations []ghAnnotation
		if err := json.Unmarshal([]byte(strings.TrimSpace(out.stdout)), &pageAnnotations); err != nil {
			return nil, fmt.Sprintf("annotations decode: %v", err), nil
		}
		annotations = append(annotations, pageAnnotations...)
		if len(pageAnnotations) < 30 {
			return annotations, "", nil
		}
	}
}

// cancelledBy returns the @login of the person who cancelled the run, or "".
func cancelledBy(annotations []ghAnnotation) string {
	const prefix = "The run was canceled by @"
	for _, annotation := range annotations {
		message := strings.Join(strings.Fields(annotation.Message), " ")
		if strings.HasPrefix(message, prefix) && strings.HasSuffix(message, ".") {
			actor := strings.TrimSuffix(strings.TrimPrefix(message, prefix), ".")
			if actor != "" && !strings.Contains(actor, " ") {
				return "@" + actor
			}
		}
	}
	return ""
}

// actionsRunID reads the run id from a job link (.../actions/runs/<id>/job/<id>).
func actionsRunID(link string) int64 {
	_, rest, ok := strings.Cut(link, "/actions/runs/")
	if !ok {
		return 0
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	id, _ := strconv.ParseInt(rest, 10, 64)
	return id
}

// rerunNotAcquired reruns runs with not-acquired jobs within the budget.
func (w *waiter) rerunNotAcquired(ctx context.Context) (continued bool, err error) {
	if w.opts.rerunUnacquired <= 0 {
		return false, nil
	}
	byRun := make(map[int64][]int64)
	blocked := make(map[int64]string)
	for _, c := range w.checks {
		class, ok := w.jobCache[c.ID]
		if !ok || !class.checked {
			continue
		}
		switch {
		case class.notAcquired:
			if class.runID > 0 && !w.rerunAttempted[c.ID] {
				byRun[class.runID] = append(byRun[class.runID], c.ID)
			}
		case class.runID == 0:
			w.reportSkip(fmt.Sprintf("check %q", c.Name), class.cancelledBy)
		case blocked[class.runID] == "":
			blocked[class.runID] = class.cancelledBy
		}
	}
	runIDs := make([]int64, 0, len(byRun)+len(blocked))
	for id := range blocked {
		runIDs = append(runIDs, id)
		delete(byRun, id)
	}
	for id := range byRun {
		runIDs = append(runIDs, id)
	}
	sort.Slice(runIDs, func(i, j int) bool { return runIDs[i] < runIDs[j] })
	anySuccess := false
	for _, runID := range runIDs {
		if actor, ok := blocked[runID]; ok {
			w.reportSkip(fmt.Sprintf("run %d", runID), actor)
			continue
		}
		if w.rerunCount >= w.opts.rerunUnacquired {
			continue
		}
		w.rerunCount++
		args := []string{"run", "rerun", strconv.FormatInt(runID, 10), "--failed"}
		if w.opts.repo != "" {
			args = append(args, "--repo", w.opts.repo)
		}
		out, runErr := runGh(ctx, args...)
		if runErr != nil {
			if ctx.Err() != nil {
				return false, runErr
			}
		}
		ok := runErr == nil && out.code == 0
		errText := ""
		if !ok {
			if runErr != nil {
				errText = runErr.Error()
			} else {
				errText = strings.TrimSpace(out.stderr)
				if errText == "" {
					errText = strings.TrimSpace(out.stdout)
				}
			}
		}
		w.reruns = append(w.reruns, rerunRecord{RunID: runID, OK: ok, Error: errText})
		if ok {
			fmt.Fprintf(w.stderr, "rerun %d/%d: run %d: gh run rerun %d --failed: ok\n", w.rerunCount, w.opts.rerunUnacquired, runID, runID)
			anySuccess = true
		} else {
			fmt.Fprintf(w.stderr, "rerun %d/%d: run %d: FAILED: %s\n", w.rerunCount, w.opts.rerunUnacquired, runID, errText)
		}
		for _, id := range byRun[runID] {
			w.rerunAttempted[id] = true
		}
		w.lastRequest = w.rt.now()
	}
	if anySuccess {
		w.etag = ""
		w.jobCache = make(map[int64]jobClassification) // it describes the previous attempt
		w.hasChecks = false
		w.checks = nil
		return true, nil
	}
	return false, nil
}

// reportSkip says once why a requested rerun is not done.
func (w *waiter) reportSkip(what, actor string) {
	reason := "it is not known why it was cancelled"
	if actor != "" {
		reason = "cancelled by " + actor
	}
	line := what + " is not rerun: " + reason
	if w.skipReported[line] {
		return
	}
	w.skipReported[line] = true
	fmt.Fprintln(w.stderr, line)
}

// wait runs the poll loop until terminal or timeout.
func (w *waiter) wait(ctx context.Context) (waitResult, error) {
	start := w.rt.now()
	var deadline time.Time
	if w.opts.timeout > 0 {
		deadline = start.Add(w.opts.timeout)
	}
	for {
		if !deadline.IsZero() && !w.rt.now().Before(deadline) {
			return w.timeoutResult(), nil
		}
		if !w.lastRequest.IsZero() {
			next := w.lastRequest.Add(w.opts.interval)
			if !deadline.IsZero() && !deadline.After(next) {
				if err := w.sleepUntil(ctx, deadline); err != nil {
					return waitResult{}, err
				}
				return w.timeoutResult(), nil
			}
			if err := w.sleepUntil(ctx, next); err != nil {
				return waitResult{}, err
			}
			if !deadline.IsZero() && !w.rt.now().Before(deadline) {
				return w.timeoutResult(), nil
			}
		}
		w.lastRequest = w.rt.now()
		w.pollCount++
		notModified, err := w.pollOnce(ctx)
		if err != nil {
			if err = w.tolerate(ctx, err); err != nil {
				return waitResult{}, err
			}
			continue
		}
		w.polledOK = true
		w.writeProgress(notModified)
		if !allCompleted(w.checks) {
			w.pollFails = 0
			continue
		}
		settled, err := w.runsSettled(ctx)
		if err != nil {
			if err = w.tolerate(ctx, err); err != nil {
				return waitResult{}, err
			}
			continue
		}
		w.pollFails = 0
		if !settled {
			continue
		}
		if err := w.classifyCancelled(ctx); err != nil {
			return waitResult{}, err
		}
		continued, err := w.rerunNotAcquired(ctx)
		if err != nil {
			return waitResult{}, err
		}
		if continued {
			continue
		}
		return w.buildResult(""), nil
	}
}

// tolerate decides what a failed poll means. A wait lasts hours, so once a poll
// has succeeded a network or API error only skips that poll; the first poll and
// maxPollFailures consecutive failures abort.
func (w *waiter) tolerate(ctx context.Context, err error) error {
	w.pollFails++
	if ctx.Err() != nil || !w.polledOK || w.pollFails >= maxPollFailures {
		return err
	}
	fmt.Fprintf(w.stderr, "warning: poll %d failed (%d of %d in a row before giving up), trying again at the next poll: %v\n",
		w.pollCount, w.pollFails, maxPollFailures, err)
	return nil
}

// runsSettled reports whether every workflow run of the head is completed.
// GitHub creates a job's check run only when the jobs it needs are finished, so
// between two stages every existing check run is completed while the run is not.
func (w *waiter) runsSettled(ctx context.Context) (bool, error) {
	sha := w.headSHA
	for _, c := range w.checks {
		if c.HeadSHA != "" {
			sha = c.HeadSHA // the runs filter needs the full SHA
			break
		}
	}
	args := []string{"api", fmt.Sprintf("repos/%s/actions/runs?head_sha=%s&per_page=100", repoAPIRoot(w.opts.repo), sha)}
	out, err := runGh(ctx, args...)
	if err != nil {
		return false, err
	}
	if out.code != 0 {
		return false, fmt.Errorf("reading the workflow runs of %s: %s", sha, describeGhFailure(args, out))
	}
	var page struct {
		WorkflowRuns []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.stdout)), &page); err != nil {
		return false, fmt.Errorf("decoding the workflow runs of %s: %w", sha, err)
	}
	for _, run := range page.WorkflowRuns {
		if !isTerminalStatus(run.Status) {
			fmt.Fprintf(w.stderr, "all check runs are completed, but workflow run %d is %s: more jobs may follow\n", run.ID, run.Status)
			return false, nil
		}
	}
	return true, nil
}

// checkOutcome classifies one check run and returns its workflow run id.
func (w *waiter) checkOutcome(c checkRun) (string, int64) {
	if !isTerminalStatus(c.Status) {
		return outcomePending, 0
	}
	switch strings.ToLower(strings.TrimSpace(c.Conclusion)) {
	case "success", "neutral", "skipped":
		return outcomeOK, 0
	case "cancelled":
		class := w.jobCache[c.ID]
		switch {
		case class.notAcquired:
			return outcomeNotAcquired, class.runID
		case w.allowFail[c.Name]:
			return outcomeAllowedFailure, class.runID
		case class.cancelledBy != "":
			return outcomeCancelled, class.runID
		}
		return outcomeUnknown, class.runID
	}
	if w.allowFail[c.Name] {
		return outcomeAllowedFailure, 0
	}
	return outcomeFailed, 0
}

// buildResult assembles the final waitResult from the last poll.
func (w *waiter) buildResult(forced string) waitResult {
	var res waitResult
	res.Checks = []resultCheck{}
	res.Failed = []resultCheck{}
	res.AllowedFailures = []resultCheck{}
	res.NotAcquired = []resultCheck{}
	var pending []resultCheck
	for _, c := range sortedCheckRuns(w.checks) {
		rc := resultCheck{Name: c.Name, Status: c.Status, Conclusion: c.Conclusion, URL: c.url()}
		outcome, runID := w.checkOutcome(c)
		rc.Outcome = outcome
		rc.RunID = runID
		if class, ok := w.jobCache[c.ID]; ok {
			rc.CancelledBy = class.cancelledBy
		}
		res.Checks = append(res.Checks, rc)
		switch outcome {
		case outcomeFailed, outcomeCancelled, outcomeUnknown:
			res.Failed = append(res.Failed, rc)
		case outcomeAllowedFailure:
			res.AllowedFailures = append(res.AllowedFailures, rc)
		case outcomeNotAcquired:
			res.NotAcquired = append(res.NotAcquired, rc)
		case outcomePending:
			pending = append(pending, rc)
		}
	}
	if len(pending) > 0 {
		res.Pending = pending
	}
	if len(w.reruns) > 0 {
		res.Reruns = append([]rerunRecord(nil), w.reruns...)
	}
	switch {
	case forced != "":
		res.Result = forced
	case len(res.Failed) > 0:
		res.Result = resultFail
	case len(w.unrunChecks(res)) > 0:
		res.Result = resultNotAcquired
	default:
		res.Result = resultPass
	}
	res.Target = w.target.raw
	res.HeadSHA = w.headSHA
	res.Repo = w.opts.repo
	res.Polls = w.pollCount
	return res
}

// unrunChecks lists the not-acquired checks --allow-fail does not name: their
// tests never ran, so the head must not read as passed.
func (w *waiter) unrunChecks(res waitResult) []resultCheck {
	var unrun []resultCheck
	for _, c := range res.NotAcquired {
		if !w.allowFail[c.Name] {
			unrun = append(unrun, c)
		}
	}
	return unrun
}

// timeoutResult builds the timeout-flavoured result.
func (w *waiter) timeoutResult() waitResult {
	return w.buildResult(resultTimeout)
}
