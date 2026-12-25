package cmdkit

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

// ConsentAnnotation marks a command that runs project commands: it refuses
// (ConsentRefuse) or asks a person on a terminal first (ConsentAsk).
const (
	ConsentAnnotation = "rush.project-consent"
	ConsentRefuse     = "refuse"
	ConsentAsk        = "ask"
)

// consentTerminal is a test seam.
var consentTerminal = func() bool { return term.IsTerminal(os.Stdin.Fd()) }

// ProjectConsentGate applies the command's consent mode to the project at cwd.
func ProjectConsentGate(cmd *cobra.Command, cwd string) error {
	mode := cmd.Annotations[ConsentAnnotation]
	if mode == "" {
		return nil
	}
	dataDir, _ := cmd.Flags().GetString("data-dir")
	err := config.CheckProjectConsent(cwd, dataDir, nil)
	var pending *config.ProjectConsentError
	if mode != ConsentAsk || !errors.As(err, &pending) || !consentTerminal() {
		return err
	}
	out := cmd.ErrOrStderr()
	fmt.Fprintf(out, "This project's config files ask for commands or provider settings:\n%s", config.ListProjectCommands(pending.Commands))
	if err := config.CheckProjectGrantAllowed(cwd, dataDir); err != nil {
		fmt.Fprintf(out, "%v\nStarting without them.\n", err)
		return nil
	}
	yes, err := Confirm(cmd.InOrStdin(), out, "Allow them for this project? [y/N] (N starts without them): ")
	if err != nil || !yes {
		return err
	}
	return config.ApproveProjectCommands(cwd, dataDir, pending.Commands)
}

// EarlyProjectConsentGate runs the gate before the command changes directory
// or creates anything.
func EarlyProjectConsentGate(cmd *cobra.Command) error {
	flag, _ := cmd.Flags().GetString("cwd")
	cwd, err := filepath.Abs(flag)
	if err != nil {
		return fmt.Errorf("failed to resolve directory: %w", err)
	}
	return ProjectConsentGate(cmd, cwd)
}

// Confirm asks a yes/no question; anything but y or yes is no.
func Confirm(in io.Reader, out io.Writer, prompt string) (bool, error) {
	fmt.Fprint(out, prompt)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}
