package login

// Fork patch: upstream's login wires its REST client (`internal/client`) into
// the auth flow so the angel can pick up new credentials over the Unix
// socket. This fork has no Go client — the web UI manages credentials
// directly — so the import is replaced with the local `internal/agent/hyper`
// catalog and the angel-sync calls are dropped. See CHANGELOG.fork.md
// section 2 ("internal/cmd/login.go") and Section 4.M before merging.

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	journal "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/journal"
	cliproc "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/proc"

	"charm.land/lipgloss/v2"
	hyperp "github.com/PHPCraftdream/rush/internal/agent/provider/hyper"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	codexauth "github.com/PHPCraftdream/rush/internal/config/domains/oauth/codex"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth/copilot"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth/hyper"
	"github.com/atotto/clipboard"
	"github.com/pkg/browser"
	"github.com/spf13/cobra"
)

var loginCmd = &cobra.Command{
	Aliases: []string{"auth"},
	Use:     "login [platform]",
	Short:   "Login Rush to a platform",
	Long: `Login Rush to a specified platform.
The platform should be provided as an argument.
Available platforms are: hyper, copilot, openai-codex (copilot also accepts the
aliases github and github-copilot). OpenAI Codex uses ChatGPT OAuth; use --device for device-code login.`,
	Example: `
# Authenticate with Charm Hyper
rush login

# Authenticate with GitHub Copilot
rush login copilot

# Force re-authentication even if already logged in
rush login -f copilot

# Authenticate with a ChatGPT subscription (browser OAuth)
rush login openai-codex

# Use the device-code flow when a local browser is unavailable
rush login openai-codex --device
  `,
	ValidArgs: []cobra.Completion{
		"hyper",
		"copilot",
		"github",
		"github-copilot",
		"openai-codex",
	},
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		app, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer app.Shutdown()

		provider := "hyper"
		if len(args) > 0 {
			provider = args[0]
		}
		force, _ := cmd.Flags().GetBool("force")
		device, _ := cmd.Flags().GetBool("device")
		// Fork merge note: upstream's signature here is (c *client.Client,
		// wsID string, force bool) because login talks to the angel over
		// the Unix socket. Our binary IS the angel, so we hand the local
		// ConfigStore directly and only forward `force`.
		switch provider {
		case "hyper":
			if device {
				return fmt.Errorf("--device is only supported with openai-codex")
			}
			return loginHyper(app.Store(), force)
		case "copilot", "github", "github-copilot":
			if device {
				return fmt.Errorf("--device is only supported with openai-codex")
			}
			return loginCopilot(app.Store(), force)
		case "openai-codex":
			return loginOpenAICodex(app.Store(), force, device)
		default:
			return fmt.Errorf("unknown platform: %s", args[0])
		}
	},
}

func loginHyper(cfg *config.ConfigStore, force bool) error {
	if !hyperp.Enabled() {
		return fmt.Errorf("hyper not enabled")
	}
	ctx := getLoginContext()

	// Fork merge note: upstream does this check via c.GetConfig(ctx, wsID).
	// We have direct access to ConfigStore so it's a local field lookup.
	if !force && cfg.HasConfigField(config.ScopeGlobal, "providers.hyper.oauth") {
		fmt.Println("You are already logged in to Hyper.")
		fmt.Println("Use --force to re-authenticate.")
		return nil
	}

	resp, err := hyper.InitiateDeviceAuth(ctx)
	if err != nil {
		return err
	}

	if clipboard.WriteAll(resp.UserCode) == nil {
		fmt.Println("The following code should be on clipboard already:")
	} else {
		fmt.Println("Copy the following code:")
	}

	fmt.Println()
	fmt.Println(lipgloss.NewStyle().Bold(true).Render(resp.UserCode))
	fmt.Println()
	fmt.Println("Press enter to open this URL, and then paste it there:")
	fmt.Println()
	fmt.Println(lipgloss.NewStyle().Hyperlink(resp.VerificationURL, "id=hyper").Render(resp.VerificationURL))
	fmt.Println()
	waitEnter()
	if err := browser.OpenURL(resp.VerificationURL); err != nil {
		fmt.Println("Could not open the URL. You'll need to manually open the URL in your browser.")
	}

	fmt.Println("Exchanging authorization code...")
	refreshToken, err := hyper.PollForToken(ctx, resp.DeviceCode, resp.ExpiresIn)
	if err != nil {
		return err
	}

	fmt.Println("Exchanging refresh token for access token...")
	token, err := hyper.ExchangeToken(ctx, refreshToken)
	if err != nil {
		return err
	}

	fmt.Println("Verifying access token...")
	introspect, err := hyper.IntrospectToken(ctx, token.AccessToken)
	if err != nil {
		return fmt.Errorf("token introspection failed: %w", err)
	}
	if !introspect.Active {
		return fmt.Errorf("access token is not active")
	}

	if err := cfg.SetConfigField(config.ScopeGlobal, "providers.hyper.api_key", token.AccessToken); err != nil {
		return err
	}
	if err := cfg.SetConfigField(config.ScopeGlobal, "providers.hyper.oauth", token); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("You're now authenticated with Hyper!")
	return nil
}

func loginCopilot(cfg *config.ConfigStore, force bool) error {
	ctx := getLoginContext()

	if !force && cfg.HasConfigField(config.ScopeGlobal, "providers.copilot.oauth") {
		fmt.Println("You are already logged in to GitHub Copilot.")
		fmt.Println("Use --force to re-authenticate.")
		return nil
	}

	diskToken, hasDiskToken := copilot.RefreshTokenFromDisk()
	var token *oauth.Token

	switch {
	case hasDiskToken:
		fmt.Println("Found existing GitHub Copilot token on disk. Using it to authenticate...")

		t, err := copilot.RefreshToken(ctx, diskToken)
		if err != nil {
			return fmt.Errorf("unable to refresh token from disk: %w", err)
		}
		token = t
	default:
		fmt.Println("Requesting device code from GitHub...")
		dc, err := copilot.RequestDeviceCode(ctx)
		if err != nil {
			return err
		}

		fmt.Println()
		fmt.Println("Open the following URL and follow the instructions to authenticate with GitHub Copilot:")
		fmt.Println()
		fmt.Println(lipgloss.NewStyle().Hyperlink(dc.VerificationURI, "id=copilot").Render(dc.VerificationURI))
		fmt.Println()
		fmt.Println("Code:", lipgloss.NewStyle().Bold(true).Render(dc.UserCode))
		fmt.Println()
		fmt.Println("Waiting for authorization...")

		t, err := copilot.PollForToken(ctx, dc)
		if err == copilot.ErrNotAvailable {
			fmt.Println()
			fmt.Println("GitHub Copilot is unavailable for this account. To signup, go to the following page:")
			fmt.Println()
			fmt.Println(lipgloss.NewStyle().Hyperlink(copilot.SignupURL, "id=copilot-signup").Render(copilot.SignupURL))
			fmt.Println()
			fmt.Println("You may be able to request free access if eligible. For more information, see:")
			fmt.Println()
			fmt.Println(lipgloss.NewStyle().Hyperlink(copilot.FreeURL, "id=copilot-free").Render(copilot.FreeURL))
		}
		if err != nil {
			return err
		}
		token = t
	}

	if err := cfg.SetConfigField(config.ScopeGlobal, "providers.copilot.api_key", token.AccessToken); err != nil {
		return err
	}
	if err := cfg.SetConfigField(config.ScopeGlobal, "providers.copilot.oauth", token); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("You're now authenticated with GitHub Copilot!")
	return nil
}

func loginOpenAICodex(cfg *config.ConfigStore, force, device bool) error {
	const providerID = "openai-codex"
	if !force && cfg.HasConfigField(config.ScopeGlobal, "providers."+providerID+".oauth") {
		fmt.Println("You are already logged in to OpenAI Codex.")
		fmt.Println("Use --force to re-authenticate.")
		return nil
	}

	ctx, cancel := cliproc.CommandSignalContext(context.Background(), os.Interrupt)
	defer cancel()
	// Ctrl-C in the link controls cancels the login exactly like SIGINT.
	ctx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	var (
		token            *oauth.Token
		err              error
		stopLinkControls func()
	)
	if device {
		token, err = codexauth.LoginDevice(ctx, func(verificationURL, userCode string) error {
			if clipboard.WriteAll(userCode) == nil {
				fmt.Println("The device code was copied to the clipboard:")
			} else {
				fmt.Println("Enter this device code:")
			}
			fmt.Println()
			fmt.Println(lipgloss.NewStyle().Bold(true).Render(userCode))
			fmt.Println()
			stopLinkControls = startOAuthLinkControls(ctx, verificationURL, interrupt)
			return nil
		})
	} else {
		token, err = codexauth.LoginBrowser(ctx, func(authorizationURL string) error {
			stopLinkControls = startOAuthLinkControls(ctx, authorizationURL, interrupt)
			return nil
		})
	}
	if stopLinkControls != nil {
		stopLinkControls()
	}
	if err != nil {
		return fmt.Errorf("OpenAI Codex login failed: %w", err)
	}
	if token == nil || token.AccessToken == "" {
		return fmt.Errorf("OpenAI Codex login returned no access token")
	}
	if err := cfg.SetConfigField(config.ScopeGlobal, "providers."+providerID+".oauth", token); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("You're now authenticated with OpenAI Codex.")
	return nil
}

func getLoginContext() context.Context {
	ctx, cancel := cliproc.CommandSignalContext(context.Background(), cliproc.CancelSignals()...)
	go func() {
		<-ctx.Done()
		cancel()
		journal.ExitWithAudit(1)
	}()
	return ctx
}

func waitEnter() {
	_, _ = fmt.Scanln()
}

// NewLoginCmd returns a fresh login command tree from the registered template.
var newLoginCmdOnce sync.Once

func NewLoginCmd() *cobra.Command {
	newLoginCmdOnce.Do(func() {
		// Fork merge note (origin/main 2026-05-16 / 303b153b): upstream added
		// --force so re-running login on an already-authenticated provider
		// reports the existing token instead of starting a new device-auth dance.
		// Useful UX, kept verbatim.
		loginCmd.Flags().BoolP("force", "f", false, "Force re-authentication even if already logged in")
		loginCmd.Flags().Bool("device", false, "Use device-code authentication instead of browser login")
	})
	return cmdkit.DeepFreshCmd(loginCmd)
}
