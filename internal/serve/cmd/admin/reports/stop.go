package reports

import (
	"bufio"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var ErrWrongPassword = errors.New("wrong password")

type passwordError struct{}

func (passwordError) Error() string { return ErrWrongPassword.Error() }
func (passwordError) Unwrap() error { return ErrWrongPassword }
func (passwordError) ExitCode() int { return 76 }

func NewStopCommand() *cobra.Command {
	var reason string
	var local, lock, lift, status, global, jsonOut, passwordStdin bool
	c := &cobra.Command{Use: "stop <duration>", Short: "Pause new Rush work temporarily", Args: cobra.MaximumNArgs(1), Long: `Refuse new run work for a duration (e.g. 2h, 2d) in the chosen scope.
Setting or lifting a stop defaults to the global scope; --local targets
the current workspace.

--status with neither scope flag checks the global stop first, then the
workspace's; --global or --local reports exactly one of them (--json for
stable machine-readable output). --lift removes an active stop early; it
cannot be combined with a duration, --reason or --lock. --reason records a
free-text reason; --lock password-protects the stop (password via
--password-stdin).`, RunE: func(cmd *cobra.Command, args []string) error {
		if local && global {
			return fmt.Errorf("--local and --global are mutually exclusive")
		}
		if status && (lift || lock || len(args) != 0 || reason != "" || passwordStdin) {
			return fmt.Errorf("--status cannot be combined with stop mutation options")
		}
		if lift && (lock || len(args) != 0 || reason != "") {
			return fmt.Errorf("--lift cannot be combined with duration, --reason, or --lock")
		}
		if !status && !lift && len(args) == 0 {
			return fmt.Errorf("duration required (e.g. 2h, 2d); use --lift or --status")
		}
		if !status && jsonOut {
			return fmt.Errorf("--json is only valid with --status")
		}
		if !status && global {
			return fmt.Errorf("--global is only valid with --status")
		}

		cwd := workspaceCwd(cmd)
		dataFlag := ""
		if f := cmd.Flag("data-dir"); f != nil {
			dataFlag = f.Value.String()
		}
		globalDir := filepath.Dir(stopctl.GlobalPath())
		scope, dataDir := "global", globalDir
		resolveLocal := func() (string, error) {
			return config.ResolveDataDirectory(cwd, dataFlag)
		}
		if local {
			dir, err := resolveLocal()
			if err != nil {
				return err
			}
			scope, dataDir = "local", dir
		}
		if status {
			if global {
				scope, dataDir = "global", globalDir
			} else if local {
				scope = "local"
			} else {
				s, active, err := readTarget(globalDir, "global")
				if err != nil {
					return err
				}
				if active {
					return printStatus(cmd, s, true, jsonOut)
				}
				dir, err := resolveLocal()
				if err != nil {
					return err
				}
				s, active, err = readTarget(dir, "local")
				if err != nil {
					return err
				}
				return printStatus(cmd, s, active, jsonOut)
			}
			s, active, err := readTarget(dataDir, scope)
			if err != nil {
				return err
			}
			return printStatus(cmd, s, active, jsonOut)
		}
		if lift {
			return stopctl.Mutate(dataDir, scope, func(current stopctl.Stop, currentExists bool) (stopctl.Stop, bool, error) {
				if currentExists && current.Hash != "" {
					if err := authenticate(cmd, passwordStdin, current); err != nil {
						return stopctl.Stop{}, false, err
					}
				}
				return stopctl.Stop{}, true, nil
			})
		}
		duration, err := stopctl.ParseDuration(args[0])
		if err != nil || duration <= 0 || duration > 30*24*time.Hour {
			return fmt.Errorf("duration must be positive and no more than 30 days")
		}
		s := stopctl.Stop{End: time.Now().Add(duration).UTC(), CreatedAt: time.Now().UTC(), Reason: reason, Scope: scope}
		if s.Reason == "" {
			s.Reason = "Stopped by user"
		}
		if lock {
			password, err := getPassword(cmd, passwordStdin, true)
			if err != nil {
				return err
			}
			s.Salt, s.Hash, err = stopctl.HashPassword(password)
			if err != nil {
				return err
			}
			s.Iterations = stopctl.Iterations
		}
		return stopctl.Mutate(dataDir, scope, func(current stopctl.Stop, currentExists bool) (stopctl.Stop, bool, error) {
			if currentExists && current.Hash != "" {
				if err := authenticate(cmd, passwordStdin, current); err != nil {
					return stopctl.Stop{}, false, err
				}
				if s.Hash == "" {
					s.Salt, s.Hash, s.Iterations = current.Salt, current.Hash, current.Iterations
				}
			}
			return s, false, nil
		})
	}}
	c.Flags().StringVar(&reason, "reason", "", "Reason for the stop")
	c.Flags().BoolVar(&local, "local", false, "Apply to the current workspace")
	c.Flags().BoolVar(&lock, "lock", false, "Password-protect this stop")
	c.Flags().BoolVar(&lift, "lift", false, "Lift the stop")
	c.Flags().BoolVar(&status, "status", false, "Show stop status")
	c.Flags().BoolVar(&global, "global", false, "Show global stop status")
	c.Flags().BoolVar(&jsonOut, "json", false, "Print stable JSON status")
	c.Flags().BoolVar(&passwordStdin, "password-stdin", false, "Read password from stdin")
	return c
}

type statusOutput struct {
	InForce bool       `json:"in_force"`
	Scope   string     `json:"scope"`
	End     *time.Time `json:"end"`
	Reason  string     `json:"reason"`
	Locked  bool       `json:"locked"`
}

func printStatus(cmd *cobra.Command, s stopctl.Stop, active, jsonOut bool) error {
	if jsonOut {
		out := statusOutput{InForce: active}
		if active {
			end := s.End.UTC()
			out.Scope, out.End, out.Reason, out.Locked = s.Scope, &end, s.Reason, s.Hash != ""
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
	}
	if !active {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No stop is in force.\nLocked: no")
		return err
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Stop in force (%s) until %s: %s\nLocked: %s\n", s.Scope, s.End.Local().Format(time.RFC3339), s.Reason, yesNo(s.Hash != ""))
	return err
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

func workspaceCwd(cmd *cobra.Command) string {
	if f := cmd.Flag("cwd"); f != nil && f.Value.String() != "" {
		return f.Value.String()
	}
	cwd, _ := os.Getwd()
	return cwd
}

func readTarget(dataDir, scope string) (stopctl.Stop, bool, error) {
	s, active, err := stopctl.ReadTarget(dataDir, scope)
	if errors.Is(err, os.ErrNotExist) {
		return stopctl.Stop{}, false, nil
	}
	return s, active, err
}

func authenticate(cmd *cobra.Command, stdin bool, s stopctl.Stop) error {
	for attempt := 0; attempt < 3; attempt++ {
		password, err := getPassword(cmd, stdin, false)
		if err != nil {
			if attempt > 0 && errors.Is(err, io.EOF) {
				return passwordError{}
			}
			return err
		}
		if stopctl.VerifyPassword(password, s.Salt, s.Hash, s.Iterations) {
			return nil
		}
	}
	return passwordError{}
}

func getPassword(cmd *cobra.Command, stdin bool, twice bool) (string, error) {
	in := cmd.InOrStdin()
	terminal := isTerminal(in)
	if stdin || !terminal {
		reader, ok := in.(*bufio.Reader)
		if !ok {
			reader = bufio.NewReader(in)
			cmd.SetIn(reader)
		}
		readLine := func() (string, error) {
			line, err := reader.ReadString('\n')
			if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
				return "", err
			}
			return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), nil
		}
		password, err := readLine()
		if err != nil {
			return "", err
		}
		if twice && terminal && !stdin {
			confirm, err := readLine()
			if err != nil {
				return "", err
			}
			if !hmac.Equal([]byte(password), []byte(confirm)) {
				return "", fmt.Errorf("passwords do not match")
			}
		}
		return password, nil
	}
	file, ok := in.(*os.File)
	if !ok {
		return "", fmt.Errorf("interactive password input unavailable; use --password-stdin")
	}
	_, _ = fmt.Fprint(cmd.ErrOrStderr(), "Password: ")
	password, err := term.ReadPassword(int(file.Fd()))
	if err != nil {
		return "", err
	}
	_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	if twice {
		_, _ = fmt.Fprint(cmd.ErrOrStderr(), "Confirm password: ")
		confirm, confirmErr := term.ReadPassword(int(file.Fd()))
		if confirmErr != nil {
			return "", confirmErr
		}
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
		if !hmac.Equal(password, confirm) {
			return "", fmt.Errorf("passwords do not match")
		}
	}
	return string(password), nil
}

func isTerminal(input any) bool {
	file, ok := input.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}
