// Fork-only file: `--fail-on-review` maps a "fail" reviewer verdict, and a
// review that ended without a usable one, to dedicated process exit codes, without changing anything else about `rush
// run`'s behavior.
package runfinish

import (
	"fmt"

	"github.com/PHPCraftdream/rush/internal/app"
)

// reviewFailExitCode is the dedicated exit code for `rush run
// --fail-on-review` when the run completed but the reviewer verdict is
// exactly "fail". `rush run`'s existing exit-code vocabulary is 0
// (success, including a review-fail without the flag), 1 (generic error)
// and 124 (timeout force-kill); code 3 is unoccupied for run. Note that
// `rush ping` separately uses code 3 for its "degraded" status — that is a
// different subcommand's vocabulary and unrelated here. The code is part of
// the public contract for wrapper scripts and completion notifications: it
// must not change silently.
const reviewFailExitCode = 3

// reviewMissingExitCode is the code of `rush run --fail-on-review` when a
// reviewer ran and nothing can be concluded from it: the review turn failed
// ("error"), gave no verdict ("unparsed") or passed the run without checking
// anything ("unverified"). Public contract like code 3.
const reviewMissingExitCode = 4

// ReviewFailError is returned by RunE when --fail-on-review is set and the
// automatic reviewer rejected the run. It carries an explicit process exit
// code so the CLI framework's exit-code plumbing can honor it.
type ReviewFailError struct {
	Verdict   string
	SessionID string
}

// Error renders the operator-facing message shown in completion
// notifications. It names the flag, the verdict and the exit code, and
// points at where to read the full review.
func (e *ReviewFailError) Error() string {
	readHint := "Read the review: rush result --review <envelope path or session id>"
	if e.SessionID != "" {
		readHint = "Read the review: rush result " + e.SessionID + " --review"
	}
	if e.Verdict != "fail" {
		return fmt.Sprintf("review verdict is %q (--fail-on-review): the run itself completed, "+
			"but its review gave no usable verdict; exiting with code %d. %s", e.Verdict, reviewMissingExitCode, readHint)
	}
	return "review verdict is \"fail\" (--fail-on-review): the run itself " +
		"completed, but the reviewer rejected it; exiting with code " +
		"3. " + readHint
}

// ExitCode implements the exit-coder interface consumed by the CLI
// framework; it is what turns this error into exit code 3 or 4.
func (e *ReviewFailError) ExitCode() int {
	if e.Verdict == "fail" {
		return reviewFailExitCode
	}
	return reviewMissingExitCode
}

// ResultExitError maps a successfully returned envelope onto the error that
// still makes the process exit non-zero: a broken JSON output contract
// (code 1), or, under --fail-on-review, a "fail" verdict (code 3) or a review
// without a usable one (code 4).
func ResultExitError(res *app.RunResult, failOnReview bool) error {
	if res == nil {
		return nil
	}
	if res.ExitReason == "invalid_json" {
		return &app.RunIncompleteError{Reason: res.ExitReason, Detail: res.Error}
	}
	if _, hit := ReviewVerdictExitCode(res.ReviewVerdict, failOnReview); hit {
		return &ReviewFailError{Verdict: res.ReviewVerdict, SessionID: res.SessionID}
	}
	return nil
}

// ReviewVerdictExitCode maps a run envelope's review verdict to a process
// exit code under the --fail-on-review flag: "fail" is reviewFailExitCode;
// unverified, unparsed and error are reviewMissingExitCode, because a lost
// review must not look like a passed one. pass, pass_with_notes and the empty
// verdict (no reviewer ran) return (0, false): success. A false flag means `rush run`'s
// behavior is completely unchanged; only the process exit code is ever
// affected, never the stdout envelope.
func ReviewVerdictExitCode(verdict string, failOnReview bool) (int, bool) {
	if !failOnReview {
		return 0, false
	}
	switch verdict {
	case "", "pass", "pass_with_notes":
		return 0, false
	case "fail":
		return reviewFailExitCode, true
	default:
		return reviewMissingExitCode, true
	}
}
