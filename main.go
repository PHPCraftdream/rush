// Package main is the entry point for the Rush CLI, an AI coding assistant
// built for delegation from orchestrators and scripts. The command tree
// lives in internal/cmd; the default `rush` invocation starts the fork's
// TCP-based WebSocket server (internal/server) and opens the web UI: /auth
// and /auth/check issue and verify the session cookie, /ws carries the
// session/agent protocol, and / serves the embedded React build.
package main

import (
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strings"
	"time"

	rushlog "github.com/PHPCraftdream/rush/internal/kit/diag/log"
	_ "github.com/PHPCraftdream/rush/internal/kit/sys/dns"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli"
)

const (
	// psGuardBudget bounds the source-tree guard for standalone `rush ps`
	// only; expiry denies fail closed. Every other invocation keeps the
	// historical synchronous guard with no deadline.
	psGuardBudget = 750 * time.Millisecond
	// psReportBudget bounds the stderr report of a guard denial so a full
	// or wedged stderr pipe cannot hang the exit path.
	psReportBudget = 250 * time.Millisecond
)

// guardSourceTreeRun runs guard under budget. The guard only stats/reads
// ancestor paths (no environment writes), so a still-running goroutine
// after expiry is harmless; the denial is fail closed.
func guardSourceTreeRun(guard func() error, budget time.Duration) error {
	ch := make(chan error, 1)
	go func() { ch <- guard() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(budget):
		return fmt.Errorf("rush ps: source-tree guard did not finish within %s; denied (fail closed)", budget)
	}
}

// reportBounded writes msg to w under a budget; on expiry it gives up (the
// caller exits the process right after, ending any abandoned write).
func reportBounded(w *os.File, msg string, budget time.Duration) {
	done := make(chan struct{})
	go func() {
		fmt.Fprintln(w, msg)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(budget):
	}
}

func main() {
	stopSignals := cli.InstallProcessStop()
	defer stopSignals()
	// One command tree per process: built here (consuming RUSH_PASSWORD via
	// adoptPasswordEnv) and handed to cli.ExecuteWithRoot so the ps gate
	// reuses the same root. A .env cannot supply RUSH_PASSWORD anyway (the
	// RUSH_ prefix is refused by env.dotenvRefused).
	root := cli.NewRootCmd()
	psOnly := cli.IsPSInvocation(root)
	// Guard against running from inside the source tree. Package init()
	// functions (internal/dns) necessarily run before main(); cmd dispatch,
	// job-object assignment, and the pprof listener run strictly after this
	// check, because a stale dev binary can silently cause incorrect
	// behavior even for --help and --version.
	if psOnly {
		if err := guardSourceTreeRun(platform.GuardSourceTreeRun, psGuardBudget); err != nil {
			reportBounded(os.Stderr, err.Error(), psReportBudget)
			os.Exit(1)
		}
	} else if err := platform.GuardSourceTreeRun(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Before anything reads configuration or proxy variables. Skipped for
	// standalone `rush ps` only: LoadDotenv mutates the process environment
	// so it cannot be deadline-bounded safely, and env.dotenvRefused already
	// blocks every variable Rush reads for configuration, so ps reads
	// nothing a .env could change.
	if !psOnly {
		if skipped := env.LoadDotenv(".env"); len(skipped) > 0 {
			fmt.Fprintf(os.Stderr, "rush: ignored from .env (set them in the environment instead): %s\n",
				strings.Join(skipped, ", "))
		}
	}

	if psOnly {
		// ps spawns no children, so job-object assignment is skipped for it.
	} else if err := platform.AssignToNewJobObject(); err != nil {
		slog.Debug("Job object assignment skipped", "error", err)
	}

	if os.Getenv("RUSH_PROFILE") != "" {
		password := rand.Text()
		banner := fmt.Sprintf("rush: pprof at http://pprof:%s@localhost:6060/debug/pprof/\n", password)
		if psOnly {
			reportBounded(os.Stderr, banner, psReportBudget)
		} else {
			fmt.Fprint(os.Stderr, banner)
		}
		go func() {
			handler := rushlog.GuardPprof(password, http.DefaultServeMux)
			if httpErr := http.ListenAndServe("localhost:6060", handler); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}

	cli.ExecuteWithRoot(root)
}
