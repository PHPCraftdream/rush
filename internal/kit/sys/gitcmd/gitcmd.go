// Package gitcmd runs git child processes: the helpers of the `rush worktree`
// commands, and the hook-variable stripping every repository probe shares. It
// is a leaf so any layer can import it.
package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
)

var hookEnvVars = map[string]bool{
	"GIT_DIR": true, "GIT_WORK_TREE": true,
	"GIT_COMMON_DIR": true, "GIT_INDEX_FILE": true,
}

var commandFlags = []string{"--no-pager", "-c", "core.fsmonitor=false"}

var inspectionCommands = map[string]bool{
	"status": true, "diff": true, "log": true, "show": true, "blame": true,
	"rev-parse": true, "ls-files": true, "show-ref": true,
	"cat-file": true, "check-ignore": true, "rev-list": true, "merge-base": true,
	"ls-tree": true, "for-each-ref": true, "describe": true, "diff-tree": true,
	"symbolic-ref": true,
	"shortlog":     true, "grep": true, "diff-index": true, "ls-remote": true,
}

// WithoutHookEnv returns env without the git variables hooks export.
func WithoutHookEnv(env []string) []string {
	filtered := make([]string, 0, len(env))
	for _, entry := range env {
		if i := strings.IndexByte(entry, '='); i > 0 && hookEnvVars[entry[:i]] {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func commandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-c" || arg == "-C" {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return i
	}
	return -1
}

func guardedArgs(args []string) []string {
	index := commandIndex(args)
	if index < 0 {
		// Without a command the flags go first: after `--version` git reads
		// them as that option's arguments and fails.
		return append(append([]string{}, commandFlags...), args...)
	}
	out := append([]string{}, args[:index]...)
	out = append(out, commandFlags...)
	if inspectionCommands[args[index]] {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	if args[index] == "worktree" && len(args) > index+1 && args[index+1] == "list" {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	if args[index] == "stash" && len(args) > index+1 && args[index+1] == "list" {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	if args[index] == "remote" && (len(args) == index+1 || (len(args) > index+2 && args[index+1] == "get-url")) {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	if args[index] == "branch" && safeBranchInspection(args[index+1:]) {
		out = append(out, "-c", "core.hooksPath=/dev/null")
	}
	out = append(out, args[index])
	switch args[index] {
	case "diff", "log", "show":
		out = append(out, "--no-ext-diff", "--no-textconv")
	case "blame":
		out = append(out, "--no-textconv")
	}
	return append(out, args[index+1:]...)
}

func safeBranchInspection(args []string) bool {
	if len(args) == 0 {
		return true
	}
	for _, arg := range args {
		if arg == "--show-current" || arg == "--list" || arg == "-l" ||
			arg == "-a" || arg == "-r" || arg == "-v" || arg == "-vv" ||
			arg == "--all" || arg == "--contains" || strings.HasPrefix(arg, "--format=") ||
			arg == "--format" {
			continue
		}
		return false
	}
	return true
}

// StripHookEnv gives cmd the process environment without the hook
// variables: rush is often launched from a git hook, and a stale GIT_DIR
// would redirect the call to another repository.
func StripHookEnv(cmd *exec.Cmd) {
	cmd.Env = WithoutHookEnv(os.Environ())
	if len(cmd.Args) > 0 {
		base := filepath.Base(cmd.Args[0])
		if strings.EqualFold(base, "git") || strings.EqualFold(base, "git.exe") {
			cmd.Args = append([]string{cmd.Args[0]}, guardedArgs(cmd.Args[1:])...)
		}
	}
}

// Command builds `git <args>` rooted in dir with the hook variables stripped.
func Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = dir
	StripHookEnv(cmd)
	return cmd
}

// Output runs a command built by Command and returns its raw stdout. The
// error includes stderr and names args, so a caller may leave out global
// flags it added.
func Output(cmd *exec.Cmd, args []string) ([]byte, error) {
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, failure(args, cmd.Dir, stderr.String(), err)
	}
	return out, nil
}

// Bytes runs one git command in dir and returns its untrimmed stdout.
func Bytes(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return Output(Command(ctx, dir, args...), args)
}

// In runs one git command in dir and returns its trimmed stdout.
func In(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := Bytes(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Combined runs one git command in dir and returns its trimmed
// stdout+stderr, on failure too, so conflict messages can be parsed.
func Combined(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := Command(ctx, dir, args...).CombinedOutput()
	trimmed := strings.TrimSpace(string(out))
	if err != nil {
		return trimmed, failure(args, dir, trimmed, err)
	}
	return trimmed, nil
}

// ExitCode extracts the exit code of a finished command; ok=false when it
// could not start or err is not an exit-status error.
func ExitCode(err error) (int, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

func failure(args []string, dir, output string, err error) error {
	if msg := strings.TrimSpace(output); msg != "" {
		return fmt.Errorf("git %s in %s failed: %s: %w",
			strings.Join(args, " "), dir, msg, err)
	}
	return fmt.Errorf("git %s in %s failed: %w",
		strings.Join(args, " "), dir, err)
}
