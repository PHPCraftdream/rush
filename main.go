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

	rushlog "github.com/PHPCraftdream/rush/internal/kit/diag/log"
	_ "github.com/PHPCraftdream/rush/internal/kit/sys/dns"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli"
)

func main() {
	stopSignals := cli.InstallProcessStop()
	defer stopSignals()
	// Guard against running from inside the source tree. Package init()
	// functions (internal/dns) necessarily run before main(); cmd dispatch,
	// job-object assignment, and the pprof listener — runs strictly after this check, because a stale dev
	// binary can silently cause incorrect behavior even for --help and
	// --version.
	if err := platform.GuardSourceTreeRun(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Before anything reads configuration or proxy variables.
	if skipped := env.LoadDotenv(".env"); len(skipped) > 0 {
		fmt.Fprintf(os.Stderr, "rush: ignored from .env (set them in the environment instead): %s\n",
			strings.Join(skipped, ", "))
	}

	if err := platform.AssignToNewJobObject(); err != nil {
		slog.Debug("Job object assignment skipped", "error", err)
	}

	if os.Getenv("RUSH_PROFILE") != "" {
		password := rand.Text()
		fmt.Fprintf(os.Stderr, "rush: pprof at http://pprof:%s@localhost:6060/debug/pprof/\n", password)
		go func() {
			handler := rushlog.GuardPprof(password, http.DefaultServeMux)
			if httpErr := http.ListenAndServe("localhost:6060", handler); httpErr != nil {
				slog.Error("Failed to pprof listen", "error", httpErr)
			}
		}()
	}

	cli.Execute()
}
