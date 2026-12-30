package clientcmd

import (
	"context"
	"fmt"
	"html"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/flanksource/incident-commander/auth/oidc/static"
	"github.com/flanksource/incident-commander/auth/oidcclient"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	"github.com/spf13/cobra"
)

var AuthLoginCmd = &cobra.Command{
	Use:   "login",
	Short: "Log in via OIDC browser flow, or store an access token with --token",
	RunE:  runAuthLogin,
}

var (
	loginServer          string
	loginToken           string
	loginCredentialStore string
	loginName            string
)

func init() {
	AuthLoginCmd.Flags().StringVar(&loginServer, "server", "", "Mission Control server URL (required)")
	AuthLoginCmd.Flags().StringVar(&loginToken, "token", "", "Store this access token instead of starting the OIDC browser flow")
	AuthLoginCmd.Flags().StringVar(&loginCredentialStore, "credential-store", "",
		"Where to keep credentials: keychain (OS keychain) or file. Detected once at login and recorded in the config")
	AuthLoginCmd.Flags().StringVar(&loginName, "name", "",
		"Saved context to give the login to, without making it the current one. By default the context is named after the server's host and becomes current")
	_ = AuthLoginCmd.MarkFlagRequired("server")
	AuthLoginCmd.MarkFlagsMutuallyExclusive("name", "token")
	AuthLoginCmd.MarkFlagsMutuallyExclusive("name", "credential-store")
}

func runAuthLogin(cmd *cobra.Command, _ []string) error {
	apiServer, err := mccontext.ResolveAPIBase(loginServer)
	if err != nil {
		return err
	}
	if loginToken != "" {
		contextName, store, err := saveTokenContext(apiServer, loginToken)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Token stored for %s (%s)\n", apiServer, store)
		fmt.Fprintf(cmd.OutOrStdout(), "Context %q saved for %s\n", contextName, apiServer)
		fmt.Fprintf(cmd.OutOrStdout(), "Run `whoami` to verify connectivity.\n")
		return nil
	}

	tokens, endpoints, err := performOIDCLoginForAPIBase(cmd, apiServer, cmd.OutOrStdout())
	if err != nil {
		return err
	}
	if loginName != "" {
		if err := SaveContextLogin(loginName, apiServer, tokens, endpoints); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "\nLogin successful!\n\nContext %q has a new login for %s\n", loginName, apiServer)
		return nil
	}
	contextName, store, err := saveLoginContext(apiServer, tokens, endpoints)
	if err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "\nLogin successful!\n\n")
	fmt.Fprintf(cmd.OutOrStdout(), "Credentials saved to: %s (%s)\n", mccontext.ConfigDir(), store)
	fmt.Fprintf(cmd.OutOrStdout(), "Context %q saved for %s\n", contextName, apiServer)
	fmt.Fprintf(cmd.OutOrStdout(), "Access token expires: %s\n", tokens.ExpiresAt.Format(time.RFC3339))

	return nil
}

func performOIDCLoginForAPIBase(cmd *cobra.Command, apiServer string, status io.Writer) (*oidcclient.Tokens, *oidcclient.Discovery, error) {
	var lastErr error
	for _, loginServer := range mccontext.OIDCLoginServerCandidates(apiServer) {
		tokens, endpoints, err := oidcLogin(cmd, loginServer, status)
		if err == nil {
			return tokens, endpoints, nil
		}
		lastErr = err
	}
	return nil, nil, fmt.Errorf("OIDC login failed for %s: %w", apiServer, lastErr)
}

func saveLoginContext(serverURL string, tokens *oidcclient.Tokens, endpoints *oidcclient.Discovery) (string, string, error) {
	return saveAuthContext(serverURL, func(ctx *mccontext.MCContext) {
		ctx.SetOIDCTokens(tokens)
		ctx.Endpoints = endpoints
	})
}

func saveTokenContext(serverURL, token string) (string, string, error) {
	return saveAuthContext(serverURL, func(ctx *mccontext.MCContext) {
		ctx.Token = token
		ctx.OIDC = nil
		ctx.NeedsReauth = ""
	})
}

func saveAuthContext(serverURL string, apply func(*mccontext.MCContext)) (string, string, error) {
	cfg, err := mccontext.LoadConfig()
	if err != nil {
		return "", "", err
	}
	if err := mccontext.ChooseCredentialStore(cfg, loginCredentialStore); err != nil {
		return "", "", err
	}

	name := mccontext.ServerToContextName(serverURL)
	ctx := mccontext.MCContext{Name: name, Server: serverURL}
	if existing := cfg.GetContext(name); existing != nil {
		ctx = *existing
		ctx.Server = serverURL
	}
	apply(&ctx)
	cfg.SetContext(ctx)
	cfg.CurrentContext = name
	return name, cfg.CredentialStore, mccontext.SaveConfig(cfg)
}

// SaveContextLogin gives the saved context called name a new login to server,
// and does not make the context current.
func SaveContextLogin(name, server string, tokens *oidcclient.Tokens, endpoints *oidcclient.Discovery) error {
	cfg, err := mccontext.LoadConfig()
	if err != nil {
		return err
	}
	existing := cfg.GetContext(name)
	if existing == nil {
		return fmt.Errorf("context %q is no longer saved", name)
	}
	if existing.Server != server {
		return fmt.Errorf("context %q is for %s, and the login is to %s", name, existing.Server, server)
	}
	updated := *existing
	updated.SetOIDCTokens(tokens)
	updated.Endpoints = endpoints
	cfg.SetContext(updated)
	return mccontext.SaveConfig(cfg)
}

var oidcLogin = PerformOIDCLogin

// PerformOIDCLogin runs the authorization-code flow with PKCE and returns the
// tokens along with the provider metadata they came from, so the caller can pin
// the token endpoint instead of re-discovering it on every refresh.
func PerformOIDCLogin(cmd *cobra.Command, serverURL string, status io.Writer) (*oidcclient.Tokens, *oidcclient.Discovery, error) {
	if status == nil {
		status = io.Discard
	}
	login, err := startOIDCLogin(serverURL)
	if err != nil {
		return nil, nil, err
	}
	fmt.Fprintf(status, "Opening browser for login...\n%s\n\n", login.URL)
	if err := openBrowser(login.URL); err != nil {
		fmt.Fprintf(status, "Failed to open browser: %v\nOpen the URL manually.\n\n", err)
	}
	return login.Wait(context.Background())
}

func renderCallbackSuccessHTML(serverURL string) string {
	assetBase := html.EscapeString(serverURL + "/oidc/static/")
	return strings.ReplaceAll(static.CallbackSuccessHTML, "/oidc/static/", assetBase)
}

func openBrowser(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("cmd", "/c", "start", "", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
