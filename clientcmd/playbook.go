package clientcmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/flanksource/clicky"
	"github.com/flanksource/commons/logger"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	sdk "github.com/flanksource/mission-control-sdk/go/client"
	"github.com/flanksource/mission-control-sdk/go/clientapi"
	"github.com/spf13/cobra"
)

// hiddenFormatFlags lists format flags that clicky defines but aren't
// functional for playbook output. They are hidden from --help on
// playbook run and cached playbook subcommands.
var hiddenFormatFlags = []string{"csv", "dump-schema", "filter", "format", "pdf", "table", "tree"}

// Playbook is the parent command for playbook operations. The client owns the
// remote surfaces (list, run); the server binary attaches local execution via
// LocalRunHandler and the Submit subcommand.
var Playbook = &cobra.Command{
	Use: "playbook",
}

// LocalRunHandler, when set by the full mission-control binary, executes a
// playbook from a local YAML file. The slim faro client leaves it nil and
// only supports running playbooks by id/name against a remote server.
var LocalRunHandler func(cmd *cobra.Command, args []string) error

// Shared parameter flag (read by both the remote client and local execution).
var ParamFile string

var (
	playbookNamespace       string
	playbookWait            bool
	playbookPollInterval    time.Duration
	playbookConfigID        string
	playbookComponentID     string
	playbookCheckID         string
	playbookListConfigID    string
	playbookListComponentID string
	playbookListCheckID     string
	playbookListJSON        bool
)

var Run = &cobra.Command{
	Use:          "run <playbook.yaml|playbook-id|namespace/name|name> [key=value ...]",
	Short:        "Run a playbook from a local YAML file or the configured Mission Control API",
	Args:         cobra.MinimumNArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isExistingFile(args[0]) {
			if LocalRunHandler == nil {
				return fmt.Errorf("local playbook execution is not supported by this binary; provide a playbook id or namespace/name")
			}
			return LocalRunHandler(cmd, args)
		}
		if f := cmd.Flags().Lookup("debug-port"); f != nil && f.Changed {
			return fmt.Errorf("--debug-port is only supported for local YAML playbook runs")
		}
		return runRemotePlaybook(cmd, args)
	},
}

var ListPlaybooks = &cobra.Command{
	Use:          "list",
	Short:        "List playbooks from the configured Mission Control API",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		if targetCount(playbookListConfigID, playbookListComponentID, playbookListCheckID) > 1 {
			return fmt.Errorf("provide at most one of --config-id, --component-id, or --check-id")
		}

		items, err := listRemotePlaybooks(cmd, sdk.PlaybookListOptions{
			ConfigID:    playbookListConfigID,
			CheckID:     playbookListCheckID,
			ComponentID: playbookListComponentID,
		})
		if err != nil {
			return err
		}
		return savePlaybookList(cmd.OutOrStdout(), items, playbookListJSON)
	},
}

func isExistingFile(path string) bool {
	stat, err := os.Stat(path)
	return err == nil && !stat.IsDir()
}

func currentAPIContext(cmd *cobra.Command) (*mccontext.MCContext, error) {
	cfg, err := mccontext.LoadConfig()
	if err != nil {
		return nil, err
	}
	mcCtx := cfg.CurrentMCContext()
	if mcCtx == nil {
		return nil, fmt.Errorf("no Mission Control context configured; run `context add --server <url> --use`")
	}
	if mcCtx.Server == "" {
		return nil, fmt.Errorf("current context %q must define a server for API playbook commands", mcCtx.Name)
	}
	if !mcCtx.HasAuth() {
		if err := EnsureContextToken(cmd, mcCtx, cmd.ErrOrStderr()); err != nil {
			return nil, err
		}
		cfg.SetContext(*mcCtx)
		if err := mccontext.SaveConfig(cfg); err != nil {
			return nil, err
		}
	}
	return mcCtx, nil
}

func playbookAPIClient(cmd *cobra.Command) (*mccontext.MCContext, *sdk.Client, error) {
	mcCtx, err := currentAPIContext(cmd)
	if err != nil {
		return nil, nil, err
	}
	return mcCtx, mccontext.NewAPIClient(mcCtx), nil
}

func listRemotePlaybooks(cmd *cobra.Command, opts sdk.PlaybookListOptions) ([]clientapi.PlaybookListItem, error) {
	_, client, err := playbookAPIClient(cmd)
	if err != nil {
		return nil, err
	}
	return client.ListPlaybooks(opts)
}

func runRemotePlaybook(cmd *cobra.Command, args []string) error {
	if targetCount(playbookConfigID, playbookComponentID, playbookCheckID) > 1 {
		return fmt.Errorf("provide at most one of --config-id, --component-id, or --check-id")
	}

	_, client, err := playbookAPIClient(cmd)
	if err != nil {
		return err
	}

	playbooks, err := client.ListPlaybooks(sdk.PlaybookListOptions{})
	if err != nil {
		return err
	}

	item, err := resolvePlaybookRef(playbooks, args[0], playbookNamespace)
	if err != nil {
		return err
	}

	params, err := buildRemoteRunParams(item.ID, args[1:])
	if err != nil {
		return err
	}

	response, err := client.RunPlaybook(params)
	if err != nil {
		return err
	}

	playbookRef := item.Namespace + "/" + item.Name
	if !playbookWait {
		logger.V(1).Infof("type=playbook_run_scheduled playbook=%s run_id=%s starts_at=%s", playbookRef, response.RunID, response.StartsAt)
		return nil
	}

	logger.V(1).Infof("type=playbook_run_scheduled playbook=%s run_id=%s starts_at=%s", playbookRef, response.RunID, response.StartsAt)
	summary, err := waitForRemotePlaybookRun(cmd.ErrOrStderr(), client, response.RunID)
	if err != nil {
		return err
	}
	if err := PrintPlaybookActionResults(cmd.OutOrStdout(), summary); err != nil {
		return err
	}
	if summary.Run.Status != clientapi.PlaybookRunStatusCompleted {
		return fmt.Errorf("playbook run status: %s", summary.Run.Status)
	}
	return nil
}

func init() {
	Playbook.PersistentFlags().StringVarP(&playbookNamespace, "namespace", "n", "default", "Namespace for playbook to run under")
	Playbook.PersistentFlags().StringVarP(&ParamFile, "params", "p", "", "YAML/JSON file containing parameters")

	clicky.BindAllFlags(Run.Flags(), "format")
	for _, f := range hiddenFormatFlags {
		_ = Run.Flags().MarkHidden(f)
	}

	Run.Flags().BoolVar(&playbookWait, "wait", true, "Wait for the playbook run to finish")
	Run.Flags().DurationVar(&playbookPollInterval, "poll-interval", 2*time.Second, "Polling interval used with --wait")
	Run.Flags().StringVar(&playbookConfigID, "config-id", "", "Config ID to run the playbook against")
	Run.Flags().StringVar(&playbookComponentID, "component-id", "", "Component ID to run the playbook against")
	Run.Flags().StringVar(&playbookCheckID, "check-id", "", "Check ID to run the playbook against")

	ListPlaybooks.Flags().StringVar(&playbookListConfigID, "config-id", "", "Only list playbooks runnable for this config ID")
	ListPlaybooks.Flags().StringVar(&playbookListComponentID, "component-id", "", "Only list playbooks runnable for this component ID")
	ListPlaybooks.Flags().StringVar(&playbookListCheckID, "check-id", "", "Only list playbooks runnable for this check ID")
	ListPlaybooks.Flags().BoolVar(&playbookListJSON, "json", false, "Print the full playbook list as JSON")

	Playbook.AddCommand(ListPlaybooks, Run)
}

type PlaybookRunOutput struct {
	Result  any                    `json:"result,omitempty" yaml:"result,omitempty"`
	Results []PlaybookActionOutput `json:"results,omitempty" yaml:"results,omitempty"`
}

type PlaybookActionOutput struct {
	Name   string `json:"name" yaml:"name"`
	Result any    `json:"result" yaml:"result"`
}

func PlaybookActionResults(summary *sdk.PlaybookSummary) PlaybookRunOutput {
	if summary == nil || len(summary.Actions) == 0 {
		return PlaybookRunOutput{Result: map[string]any{}}
	}

	actionTypes := resolveActionTypes(summary.Playbook.Spec)

	if len(summary.Actions) == 1 {
		return PlaybookRunOutput{Result: resolveActionResult(actionTypes[summary.Actions[0].Name], summary.Actions[0].Result)}
	}

	results := make([]PlaybookActionOutput, 0, len(summary.Actions))
	for _, action := range summary.Actions {
		results = append(results, PlaybookActionOutput{
			Name:   action.Name,
			Result: resolveActionResult(actionTypes[action.Name], action.Result),
		})
	}
	return PlaybookRunOutput{Results: results}
}

// resolveActionTypes parses the playbook spec to build a map from action name
// to action type, using the existing PlaybookAction.ActionType() method.
func resolveActionTypes(spec json.RawMessage) map[string]string {
	if len(spec) == 0 {
		return nil
	}
	var ps clientapi.PlaybookSpecSummary
	if err := json.Unmarshal(spec, &ps); err != nil {
		return nil
	}
	m := make(map[string]string, len(ps.Actions))
	for _, action := range ps.Actions {
		var name string
		if err := json.Unmarshal(action["name"], &name); err != nil || name == "" {
			continue
		}
		for _, actionType := range []string{"exec", "http", "sql", "ai", "pod", "logs", "notification", "gitops", "github", "azureDevopsPipeline", "prometheus", "report", "catalog"} {
			if raw := action[actionType]; len(raw) > 0 && string(raw) != "null" {
				m[name] = actionType
				break
			}
		}
	}
	return m
}

// resolveActionResult unmarshals a raw result map into the concrete action
// result type, which implements clicky.Textable for proper formatting.
func resolveActionResult(actionType string, raw map[string]any) any {
	if raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return raw
	}
	switch actionType {
	case "sql":
		var r playbookSQLResult
		if err := json.Unmarshal(data, &r); err == nil {
			return r
		}
	case "exec":
		var r playbookExecResult
		if err := json.Unmarshal(data, &r); err == nil {
			return r
		}
	case "http":
		var r playbookHTTPResult
		if err := json.Unmarshal(data, &r); err == nil {
			return r
		}
	}
	return raw
}

func PrintPlaybookActionResults(w io.Writer, summary *sdk.PlaybookSummary) error {
	output := PlaybookActionResults(summary)
	if len(output.Results) == 0 {
		if _, isMap := output.Result.(map[string]any); !isMap && output.Result != nil {
			return printClicky(w, output.Result, "pretty")
		}
	}
	return printClicky(w, output, "pretty")
}
