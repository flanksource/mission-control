package clientcmd

import (
	gocontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	sdk "github.com/flanksource/mission-control-sdk/go/client"
	"github.com/spf13/cobra"
)

var (
	whoamiJSON    bool
	whoamiRefresh bool
)

var WhoamiCmd = &cobra.Command{
	Use:          "whoami",
	Short:        "Show the current Mission Control context and connectivity",
	SilenceUsage: true,
	RunE:         runWhoami,
}

type whoamiReport struct {
	Context  whoamiContext  `json:"context"`
	Database whoamiDatabase `json:"database"`
	Auth     whoamiAuth     `json:"auth"`
}

type whoamiContext struct {
	Name         string   `json:"name,omitempty"`
	ConfigPath   string   `json:"config_path"`
	SelectedBy   string   `json:"selected_by,omitempty"`
	Server       string   `json:"server,omitempty"`
	DB           string   `json:"db,omitempty"`
	PropertyKeys []string `json:"property_keys,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type WhoamiDatabase struct {
	Configured bool   `json:"configured"`
	Status     string `json:"status"`
	URL        string `json:"url,omitempty"`
	Database   string `json:"database,omitempty"`
	User       string `json:"user,omitempty"`
	Latency    string `json:"latency,omitempty"`
	Error      string `json:"error,omitempty"`
}

type whoamiAuth struct {
	Configured    bool               `json:"configured"`
	Status        string             `json:"status"`
	Server        string             `json:"server,omitempty"`
	Endpoint      string             `json:"endpoint,omitempty"`
	TokenSource   string             `json:"token_source,omitempty"`
	TokenExpires  string             `json:"token_expires,omitempty"`
	TokenTTL      string             `json:"token_ttl,omitempty"`
	RefreshStatus string             `json:"refresh_status,omitempty"`
	User          map[string]any     `json:"user,omitempty"`
	AccessToken   *accessTokenStatus `json:"access_token,omitempty"`
	Error         string             `json:"error,omitempty"`
}

type AccessTokenStatus struct {
	ID          string     `json:"id,omitempty"`
	PersonID    string     `json:"person_id,omitempty"`
	ExpiresAt   string     `json:"expires_at,omitempty"`
	AutoRenew   bool       `json:"auto_renew"`
	Renewed     bool       `json:"renewed"`
	Status      string     `json:"status"`
	Error       string     `json:"error,omitempty"`
	ExpiresTime *time.Time `json:"-"`
}

type whoamiDatabase = WhoamiDatabase
type accessTokenStatus = AccessTokenStatus

// LocalWhoamiOps provides the database checks available only in the full server binary.
type LocalWhoamiOps interface {
	DefaultDBConnection() string
	ProbeDatabase(string) WhoamiDatabase
	InspectAccessToken(string, string) *AccessTokenStatus
}

// LocalWhoami is registered by the full server binary and remains nil in Faro.
var LocalWhoami LocalWhoamiOps

func runWhoami(cmd *cobra.Command, _ []string) error {
	cfg, err := mccontext.LoadConfig()
	if err != nil {
		return err
	}

	mcCtx := cfg.CurrentMCContext()
	report := whoamiReport{
		Context: whoamiContext{
			ConfigPath: mccontext.ConfigPath(),
		},
	}
	if mccontext.ContextFlag != "" {
		report.Context.SelectedBy = "--context"
	} else if cfg.CurrentContext != "" {
		report.Context.SelectedBy = "current_context"
	}

	if mcCtx == nil {
		report.Context.Error = "no current context"
	} else {
		report.Context.Name = mcCtx.Name
		report.Context.Server = mcCtx.Server
		report.Context.DB = redactURL(mcCtx.DB)
		report.Context.PropertyKeys = sortedMapKeys(mcCtx.Properties)
	}

	dbConn := resolvedDBConnection(mcCtx)
	report.Database = probeDatabase(dbConn)
	report.Auth = probeAuth(cmd.Context(), mcCtx, dbConn, whoamiRefresh)

	if whoamiJSON {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), string(data))
		return whoamiStatusError(report)
	}

	printWhoami(cmd.OutOrStdout(), report)
	return whoamiStatusError(report)
}

// whoamiStatusError reports only the probes that actually failed. A skipped
// database probe is not one: faro talks to the API, so a direct connection is
// optional context, not a requirement. Auth is what the command exists to
// answer, so anything short of ok — including a missing token — fails.
func whoamiStatusError(report whoamiReport) error {
	var failures []string
	if report.Database.Status != "ok" && report.Database.Status != "skipped" {
		failures = append(failures, "database="+statusLine(report.Database.Status, report.Database.Error))
	}
	if report.Auth.Status != "ok" {
		failures = append(failures, "auth="+statusLine(report.Auth.Status, report.Auth.Error))
	}
	if len(failures) == 0 {
		return nil
	}
	return fmt.Errorf("whoami status failed: %s", strings.Join(failures, " "))
}

func resolvedDBConnection(mcCtx *mccontext.MCContext) string {
	if mcCtx != nil && mcCtx.DB != "" {
		return mcCtx.DB
	}
	if LocalWhoami != nil {
		return LocalWhoami.DefaultDBConnection()
	}
	return ""
}

func probeDatabase(conn string) whoamiDatabase {
	out := whoamiDatabase{Configured: conn != ""}
	if conn == "" {
		out.Status = "skipped"
		out.Error = "no database configured"
		return out
	}

	out.URL = redactURL(conn)
	if LocalWhoami == nil {
		out.Status = "skipped"
		out.Error = "database probing is unavailable in this binary"
		return out
	}
	probe := LocalWhoami.ProbeDatabase(conn)
	probe.Configured = out.Configured
	probe.URL = out.URL
	return probe
}

func inspectAccessToken(conn, token string) *accessTokenStatus {
	if LocalWhoami == nil || conn == "" || token == "" {
		return nil
	}
	return LocalWhoami.InspectAccessToken(conn, token)
}

func probeAuth(parent gocontext.Context, mcCtx *mccontext.MCContext, dbConn string, refresh bool) whoamiAuth {
	out := whoamiAuth{Status: "skipped"}
	if mcCtx == nil {
		out.Error = "no current context"
		return out
	}
	if mcCtx.Server == "" {
		out.Error = "no server configured"
		return out
	}

	out.Configured = true
	out.Server = mcCtx.Server
	token := mcCtx.AccessToken()
	switch {
	case mcCtx.NeedsReauth != "":
		out.TokenSource = "oidc"
		out.RefreshStatus = "unavailable: " + mcCtx.NeedsReauth
		out.Status = "invalid"
		out.Error = mcCtx.ReauthError().Error()
		return out
	case mcCtx.OIDC != nil:
		out.TokenSource = "oidc"
		out.TokenExpires = formatTime(mcCtx.OIDC.ExpiresAt)
		out.TokenTTL = formatTTL(mcCtx.OIDC.ExpiresAt)
		switch {
		case !mccontext.OIDCTokenExpiring(mcCtx.OIDC):
			out.RefreshStatus = "not needed"
		case mcCtx.OIDC.RefreshToken == "":
			out.RefreshStatus = "unavailable: no refresh token"
		case !refresh:
			out.RefreshStatus = "needed"
		default:
			// --refresh spends the single-use refresh token, so it is opt-in:
			// a diagnostic must not be able to consume the credential it is
			// diagnosing.
			if err := mccontext.RefreshContextToken(mcCtx); err != nil {
				out.RefreshStatus = "failed: " + err.Error()
			} else {
				token = mcCtx.AccessToken()
				out.RefreshStatus = "refreshed"
				out.TokenExpires = formatTime(mcCtx.OIDC.ExpiresAt)
				out.TokenTTL = formatTTL(mcCtx.OIDC.ExpiresAt)
			}
		}
	case token != "":
		out.TokenSource = "context"
	}

	if token == "" {
		out.Status = "skipped"
		out.Error = "no token configured"
		return out
	}
	if out.TokenSource == "" {
		out.TokenSource = "context"
	}

	before := inspectAccessToken(dbConn, token)
	if before != nil {
		out.AccessToken = before
	}

	user, endpoint, statusCode, err := callWhoami(parent, mcCtx.Server, token)
	out.Endpoint = endpoint
	if err != nil {
		out.Status = "error"
		out.Error = err.Error()
		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			out.Status = "invalid"
		}
		return out
	}

	out.Status = "ok"
	out.User = user

	after := inspectAccessToken(dbConn, token)
	if after != nil {
		if before != nil && before.ExpiresTime != nil && after.ExpiresTime != nil && after.ExpiresTime.After(*before.ExpiresTime) {
			after.Renewed = true
		}
		out.AccessToken = after
	}
	return out
}

// LoginState is what is known of a context's login.
type LoginState string

const (
	LoginWorks    LoginState = "works"
	LoginRequired LoginState = "required"
	// LoginUnknown is a server that did not say, so a new login might not help.
	LoginUnknown LoginState = "unknown"
)

// CheckLogin asks the context's server who its login is, refreshing one that is
// about to expire. problem is why it does not work.
func CheckLogin(ctx gocontext.Context, mcCtx *mccontext.MCContext) (state LoginState, user, problem string) {
	auth := probeAuth(ctx, mcCtx, "", true)
	if mcCtx.NeedsReauth != "" {
		return LoginRequired, "", "Your login has expired or was revoked"
	}
	switch auth.Status {
	case "ok":
		for _, field := range []string{"email", "name"} {
			if value, ok := auth.User[field].(string); ok && value != "" {
				return LoginWorks, value, ""
			}
		}
		return LoginWorks, "", ""
	case "error":
		return LoginUnknown, "", auth.Error
	case "skipped":
		return LoginRequired, "", "You have not signed in yet"
	default:
		return LoginRequired, "", "Your login has expired or was revoked"
	}
}

// whoamiEndpointTimeout bounds each candidate individually. A shared budget let a hanging first
// candidate starve the second, which then failed with a derived "context deadline exceeded" —
// an error describing the timer rather than the endpoint.
var whoamiEndpointTimeout = 15 * time.Second

// whoamiAttempt records why one candidate endpoint failed, so an exhausted candidate list can
// report every URL it tried instead of only the last one.
type whoamiAttempt struct {
	endpoint string
	err      error
}

func callWhoami(parent gocontext.Context, server, token string) (map[string]any, string, int, error) {
	if parent == nil {
		parent = gocontext.Background()
	}

	var attempts []whoamiAttempt
	var lastStatus int
	candidates := whoamiEndpointCandidates(server)
	for _, endpoint := range candidates {
		base := strings.TrimSuffix(endpoint, "/auth/whoami")
		decoded, statusCode, err := whoamiAttemptOnce(parent, base, token)
		lastStatus = statusCode
		if err != nil {
			if (statusCode == http.StatusNotFound || errors.Is(err, sdk.ErrHTMLResponse)) && len(candidates) > 1 {
				attempts = append(attempts, whoamiAttempt{endpoint, err})
				continue
			}
			if statusCode == 0 {
				attempts = append(attempts, whoamiAttempt{endpoint, err})
				continue
			}
			return nil, endpoint, statusCode, err
		}
		return decoded.Payload.User, endpoint, statusCode, nil
	}
	if len(attempts) > 0 {
		return nil, "", lastStatus, whoamiAttemptsError(attempts)
	}
	return nil, "", lastStatus, fmt.Errorf("no whoami endpoint candidates for %s", server)
}

func whoamiAttemptOnce(parent gocontext.Context, base, token string) (*sdk.WhoamiResponse, int, error) {
	ctx, cancel := gocontext.WithTimeout(parent, whoamiEndpointTimeout)
	defer cancel()
	return mccontext.NewAPIClientForServer(base, token).Whoami(ctx)
}

// whoamiAttemptsError names each endpoint tried alongside its own failure. A single-candidate
// failure keeps the bare error so existing messages are unchanged.
func whoamiAttemptsError(attempts []whoamiAttempt) error {
	if len(attempts) == 1 {
		return attempts[0].err
	}
	lines := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		lines = append(lines, fmt.Sprintf("\n  %s\n    -> %s", attempt.endpoint, attempt.err))
	}
	return errors.New("no whoami endpoint answered:" + strings.Join(lines, ""))
}

func whoamiEndpointCandidates(server string) []string {
	server = strings.TrimRight(server, "/")
	candidates := []string{}
	add := func(base string) {
		if base == "" {
			return
		}
		candidates = append(candidates, strings.TrimRight(base, "/")+"/auth/whoami")
	}
	add(server)
	if strings.HasSuffix(server, "/api") {
		add(strings.TrimSuffix(server, "/api"))
	} else {
		add(server + "/api")
	}
	return uniqueStrings(candidates)
}

func init() {
	WhoamiCmd.Flags().BoolVar(&whoamiJSON, "json", false, "Print status as JSON")
	WhoamiCmd.Flags().BoolVar(&whoamiRefresh, "refresh", true, "Refresh OIDC tokens before validating")
}
