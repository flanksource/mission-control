package cmd

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/flanksource/commons/logger"
	"github.com/flanksource/commons/properties"
	"github.com/flanksource/commons/utils"
	"github.com/flanksource/duty"
	dutyApi "github.com/flanksource/duty/api"
	"github.com/flanksource/duty/secret"
	"github.com/flanksource/duty/shutdown"
	"github.com/flanksource/duty/telemetry"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"

	"github.com/flanksource/incident-commander/api"
	"github.com/flanksource/incident-commander/auth"
	"github.com/flanksource/incident-commander/auth/accesstoken"
	"github.com/flanksource/incident-commander/auth/signing"
	"github.com/flanksource/incident-commander/clientcmd"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	"github.com/flanksource/incident-commander/echo"
	"github.com/flanksource/incident-commander/jobs"
	"github.com/flanksource/incident-commander/mail"
	"github.com/flanksource/incident-commander/vars"
)

func PreRun(cmd *cobra.Command, args []string) {
	mail.SetFallbackSMTP(emailFromAddress, emailFromName)

	if isPartial, err := api.UpstreamConf.IsPartiallyFilled(); isPartial && err != nil {
		logger.Warnf("Please ensure that all the required flags for upstream is supplied: %v", err)
	}

	if api.UpstreamConf.Valid() {
		if token, err := accesstoken.Parse(api.UpstreamConf.Password); err != nil {
			logger.Fatalf("invalid upstream access token: %v", err)
		} else if token.JWK != "" {
			api.UpstreamConf.JWK = token.JWK
		}
	}

	if vars.AuthMode == auth.Clerk && auth.ClerkOrgID != "" {
		telemetry.OtelAttributes = append(telemetry.OtelAttributes, attribute.String("org.id", auth.ClerkOrgID))
	}

	for name, mapper := range map[string]*string{
		"identity-role-mapper": &auth.IdentityRoleMapper,
		"clerk-team-mapper":    &auth.ClerkTeamMapper,
	} {
		expr, err := auth.LoadTeamMapper(*mapper)
		if err != nil {
			logger.Fatalf("failed to load %s: %v", name, err)
			shutdown.ShutdownAndExit(1, fmt.Sprintf("failed to load %s: %v", name, err))
		}
		*mapper = expr
	}
}

var Root = &cobra.Command{
	Use: "incident-commander",
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		logger.UseSlog()
		if err := properties.LoadFile("mission-control.properties"); err != nil {
			logger.Errorf("%s", err.Error())
		}
		dutyApi.DefaultConfig.SkipMigrationFiles = []string{"012_changelog.sql"}
		dutyApi.DefaultConfig = dutyApi.DefaultConfig.ReadEnv()

		if _, _, err := signing.Initialize(signing.PrivateKeyPath); err != nil {
			logger.Fatalf("failed to initialize JWT signing key: %v", err)
		}

		if duty.IsEmbeddedPostgREST(dutyApi.DefaultConfig.Postgrest) {
			// For the sake of easier migration, we'll only use asymmetric key jwt for postgrest for embedded postgREST.
			// external postgREST servers will still use the old HMAC based JWT
			jwk, err := signing.PublicJWK()
			if err != nil {
				logger.Fatalf("failed to generate PostgREST JWT public key: %v", err)
			}

			dutyApi.DefaultConfig.Postgrest.JWTSecret = jwk
			dutyApi.DefaultConfig.Postgrest.JWTAud = string(signing.AudiencePostgREST)
		}

		if f := cmd.Flags().Lookup("artifact-connection"); f != nil && f.Changed {
			properties.Set("artifacts.connection", f.Value.String())
		}

		// Unless explicitly overridden, the address remote plugins dial back on is
		// derived from the effective upstream gRPC port so the two cannot drift.
		if f := cmd.Flags().Lookup("plugin-host-grpc-address"); f == nil || !f.Changed {
			api.RemotePluginHostGRPCAddress = fmt.Sprintf("127.0.0.1:%d", api.UpstreamGRPCPort)
		}

		api.DefaultArtifactConnection = properties.String(api.DefaultArtifactConnection, "artifacts.connection")
		applyContext()
	},
}

var (
	dev                               bool
	httpPort, metricsPort, devGuiPort int

	// disableKubernetes is used to run mission-control on a non-operator mode.
	disableKubernetes bool

	// Email defaults - used by SetFallbackSMTP in PreRun
	emailFromAddress string
	emailFromName    string

	deprecatedPluginJWTSecret string
)

func ServerFlags(flags *pflag.FlagSet) {
	duty.BindPFlags(flags)
	flags.IntVar(&httpPort, "httpPort", 8080, "Server port")
	flags.StringVar(&api.Namespace, "namespace", utils.Coalesce(os.Getenv("NAMESPACE"), "default"), "Namespace to use for config/secret lookups")
	flags.IntVar(&devGuiPort, "devGuiPort", 0, "Port used by a local Vite server in UI development mode (0 = random free port)")
	flags.IntVar(&metricsPort, "metricsPort", 0, "Dedicated unauthenticated metrics port (0 disables). /metrics on main server unchanged")
	flags.IntVar(&api.UpstreamGRPCPort, "upstream-grpc-port", api.UpstreamGRPCPort, "Port for upstream plugin HostService gRPC")
	flags.StringVar(&api.RemotePluginHostGRPCAddress, "plugin-host-grpc-address", api.RemotePluginHostGRPCAddress, "Address remote plugins use to reach this instance's plugin HostService gRPC back-channel. Default for spec.hostGRPCAddress.")
	flags.StringVar(&api.PluginHostTLSCertFile, "plugin-host-tls-cert", "", "TLS certificate file for the plugin HostService gRPC server (enables TLS with --plugin-host-tls-key)")
	flags.StringVar(&api.PluginHostTLSKeyFile, "plugin-host-tls-key", "", "TLS private key file for the plugin HostService gRPC server")
	flags.StringVar(&api.PluginHostTLSCAFile, "plugin-host-tls-ca", "", "PEM CA bundle advertised to remote plugins to verify the HostService TLS certificate (defaults to system roots)")
	flags.StringVar(&api.PluginHostTLSClientCAFile, "plugin-host-tls-client-ca", "", "PEM CA bundle to require and verify remote plugin client certificates on the HostService gRPC server (enables mTLS)")
	flags.StringVar(&api.PluginHostClientCertFile, "plugin-host-client-cert", "", "Client certificate Mission Control presents when dialing remote plugins that require mTLS")
	flags.StringVar(&api.PluginHostClientKeyFile, "plugin-host-client-key", "", "Client private key for --plugin-host-client-cert")
	flags.BoolVar(&dev, "dev", false, "Run in development mode")
	flags.BoolVar(&api.DisableOperators, "disable-operators", false, "Disable Kubernetes Operators")
	flags.StringVar(&api.FrontendURL, "frontend-url", "http://localhost:3000", "URL of the frontend")
	flags.StringVar(&api.PublicURL, "public-endpoint", "http://localhost:8080", "Public endpoint this instance is exposed under")
	flags.StringVar(&api.ApmHubPath, "apm-hub", "http://apm-hub:8080", "APM Hub URL")
	flags.StringVar(&api.ConfigDB, "config-db", "http://config-db:8080", "Config DB URL")
	flags.StringVar(&auth.KratosAPI, "kratos-api", "http://kratos-public:80", "Kratos API service")
	flags.StringVar(&auth.KratosAdminAPI, "kratos-admin", "http://kratos-admin:80", "Kratos Admin API service")
	flags.StringVar(&auth.ClerkJwksUrl, "clerk-jwks-url", "", "Clerk JWKS URL")
	flags.StringVar(&auth.ClerkOrgID, "clerk-org-id", "", "Clerk Organization ID")
	flags.StringVar(&vars.AuthMode, "auth", "", "Enable authentication via Kratos or Clerk. Valid values are [kratos, clerk, basic]")
	flags.StringVar(&auth.HtpasswdFile, "htpasswd-file", "htpasswd", "Path to htpasswd file for basic authentication")
	flags.BoolVar(&auth.OIDCEnabled, "oidc", false, "Enable embedded OIDC provider (requires --auth basic)")
	flags.StringVar(&signing.PrivateKeyPath, "signing-private-key", "", "Path to RSA private key PEM used to sign Mission Control JWTs (ephemeral key generated on startup if missing)")
	flags.StringVar(&emailFromAddress, "email-from-address", "no-reply@flanksource.com", "Email address of the sender")
	flags.StringVar(&emailFromName, "email-from-name", "Mission Control", "Email name of the sender")
	flags.StringSliceVar(&echo.AllowedCORS, "allowed-cors", []string{"https://app.flanksource.com", "https://beta.flanksource.com"}, "Allowed CORS credential origins")
	flags.BoolVar(&echo.UIEnabled, "ui", false, "Serve the catalog explorer UI at /ui")
	flags.StringVar(&auth.IdentityRoleMapper, "identity-role-mapper", "", "CEL-Go expression to map a Kratos identity to teams (input: identity, return: {teams: []string}). Supports file path (prefixed with 'file://').")
	flags.StringVar(&auth.ClerkTeamMapper, "clerk-team-mapper", "", "CEL-Go expression to map Clerk session claims to teams (input: claims, return: a list of team names, or {teams: []string}). Supports file path (prefixed with 'file://'). Defaults to org admins in 'admins', guests in no team, everyone else in 'viewers'.")
	flags.StringVar(&api.DefaultArtifactConnection, "artifact-connection", "", "Specify the default connection to use for artifacts (can be the connection string or the connection id)")
	flags.StringVar(&api.DefaultLLMConnection, "llm-connection", "", "Specify the default connection to use for LLM provider (can be the connection string or the connection id)")
	flags.StringVar(&secret.KMSConnection, "secret-keeper-connection", "", "Specify the connection to use for secret keepers (can be the connection string or the connection id)")

	// Deprecated flags
	flags.StringVar(&deprecatedPluginJWTSecret, "plugin-jwt-secret", "", "Deprecated: plugin JWTs use --signing-private-key")
	_ = flags.MarkDeprecated("plugin-jwt-secret", "plugin JWTs now use --signing-private-key")
	_ = flags.MarkDeprecated("artifact-connection", "use property artifacts.connection=<connection-id-or-url> instead")

	var upstreamPageSizeDefault = 500
	if val, exists := os.LookupEnv("UPSTREAM_PAGE_SIZE"); exists {
		if parsed, err := strconv.Atoi(val); err != nil {
			shutdown.ShutdownAndExit(1, fmt.Sprintf("invalid value=%s for UPSTREAM_PAGE_SIZE: %v", val, err))
		} else {
			upstreamPageSizeDefault = parsed
		}
	}

	var upstreamUserDefault = "token"
	if val, exists := os.LookupEnv("UPSTREAM_USER"); exists {
		upstreamUserDefault = val
	}

	// Flags for upstream push
	flags.StringVar(&api.UpstreamConf.Host, "upstream-host", os.Getenv("UPSTREAM_HOST"), "URL for Mission Control central instance")
	flags.StringVar(&api.UpstreamConf.Username, "upstream-user", upstreamUserDefault, "upstream username")
	flags.StringVar(&api.UpstreamConf.Password, "upstream-password", os.Getenv("UPSTREAM_PASSWORD"), "upstream password")
	flags.StringVar(&api.UpstreamConf.AgentName, "upstream-agent-name", os.Getenv("AGENT_NAME"), "name of the cluster")
	flags.StringSliceVar(&api.UpstreamConf.Labels, "upstream-labels", strings.Split(os.Getenv("UPSTREAM_LABELS"), ","), `labels in the format: "key1=value1,key2=value2"`)
	flags.IntVar(&jobs.ReconcilePageSize, "upstream-page-size", upstreamPageSizeDefault, "upstream reconciliation page size")
}

func applyContext() {
	cfg, err := mccontext.LoadConfig()
	if err != nil {
		return
	}
	ctx := cfg.CurrentMCContext()
	if ctx == nil {
		return
	}
	if ctx.DB != "" && dutyApi.DefaultConfig.ConnectionString == "" {
		dutyApi.DefaultConfig.ConnectionString = ctx.DB
	}
}

func init() {
	// http.DefaultUserAgent = api.BuildVersion
	logger.BindFlags(Root.PersistentFlags())
	properties.BindFlags(Root.PersistentFlags())
	telemetry.BindFlags(Root.PersistentFlags(), "mission-control")

	Root.PersistentFlags().StringVar(&api.CanaryCheckerPath, "canary-checker", "http://canary-checker:8080", "Canary Checker URL")
	Root.AddCommand(Serve, Sync, GoOffline, ApplicationCmd, RBACCmd, ViewCmd)

	clientcmd.RegisterClientCommands(Root)
}
