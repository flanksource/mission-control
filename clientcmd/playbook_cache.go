package clientcmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/flanksource/clicky"
	"github.com/flanksource/commons/logger"
	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	sdk "github.com/flanksource/mission-control-sdk/go/client"
	"github.com/flanksource/mission-control-sdk/go/clientapi"
	"github.com/spf13/cobra"
)

const playbookCacheFile = "playbooks.json"

func contextPlaybookCacheDir(mc *mccontext.MCContext) string {
	return filepath.Join(contextCacheDir(mc), "playbooks")
}

func populatePlaybookCache(cmd *cobra.Command, dir string) ([]string, error) {
	items, err := listRemotePlaybooks(cmd, sdk.PlaybookListOptions{})
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(items, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, playbookCacheFile), data, 0o600); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		names = append(names, playbookRef(item))
	}
	return names, nil
}

func listCachedPlaybooksFromDir(dir string) ([]clientapi.PlaybookListItem, error) {
	data, err := os.ReadFile(filepath.Join(dir, playbookCacheFile))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var items []clientapi.PlaybookListItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, err
	}
	return items, nil
}

func RegisterContextCachedPlaybookCommands(root *cobra.Command) error {
	mc, err := currentMCContext()
	if err != nil {
		return err
	}
	if mc == nil {
		return nil
	}
	items, err := listCachedPlaybooksFromDir(contextPlaybookCacheDir(mc))
	if err != nil {
		return err
	}
	return registerCachedPlaybookCommands(Playbook, root, items)
}

func registerCachedPlaybookCommands(playbookRoot, root *cobra.Command, items []clientapi.PlaybookListItem) error {
	if playbookRoot == nil {
		return nil
	}
	runRoot := findChildCommand(playbookRoot, "run")
	if runRoot == nil {
		return nil
	}
	// Register the core group before the playbook group so the Core section
	// always precedes the dynamic sections in --help.
	ensureCommandGroup(root, GroupCore)
	ensureCommandGroup(root, GroupPlaybooks)
	sort.SliceStable(items, func(i, j int) bool { return playbookRef(items[i]) < playbookRef(items[j]) })
	for _, item := range items {
		name := cachedPlaybookCommandName(runRoot, item)
		if name == "" {
			continue
		}
		if !commandExists(runRoot, name) {
			runRoot.AddCommand(newCachedPlaybookCommand(item, name))
		}
		if root != nil && !commandExists(root, name) {
			// Top-level playbook commands are surfaced directly on root; group
			// them under the "Playbook Commands" section of --help. (The copy
			// nested under `playbook run` intentionally stays ungrouped.)
			cmd := newCachedPlaybookCommand(item, name)
			cmd.GroupID = GroupPlaybooks
			root.AddCommand(cmd)
		}
	}
	return nil
}

func findChildCommand(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name {
			return child
		}
	}
	return nil
}

func cachedPlaybookCommandName(runRoot *cobra.Command, item clientapi.PlaybookListItem) string {
	name := strings.TrimSpace(item.Name)
	if name == "" {
		return ""
	}
	if !commandExists(runRoot, name) {
		return name
	}
	if item.Namespace != "" {
		return safeContextName(item.Namespace + "-" + item.Name)
	}
	return safeContextName(item.ID.String())
}

func newCachedPlaybookCommand(item clientapi.PlaybookListItem, name string) *cobra.Command {
	params := playbookParametersFromItem(item)
	targetReq := playbookTargetRequirementFromItem(item)
	values := map[string]*string{}
	var wait = true
	var pollInterval = 2 * time.Second
	var configID, componentID, checkID, paramFile string
	short := normalizeShort(item.Description)
	if short == "" {
		short = normalizeShort(item.Title)
	}
	if short == "" {
		short = fmt.Sprintf("Run playbook %s", playbookRef(item))
	}
	cmd := &cobra.Command{
		Use:          name,
		Short:        short,
		Long:         formatCachedPlaybookLong(item, params),
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if targetCount(configID, componentID, checkID) > 1 {
				return fmt.Errorf("provide at most one of --config-id, --component-id, or --check-id")
			}
			if err := validatePlaybookTargetFlags(item, targetReq, configID, componentID, checkID); err != nil {
				return err
			}
			args, err := cachedPlaybookParamArgs(cmd, params, values)
			if err != nil {
				return err
			}
			req, err := buildRemoteRunParamsWithOptions(item.ID, args, paramFile, configID, componentID, checkID)
			if err != nil {
				return err
			}
			_, client, err := playbookAPIClient(cmd)
			if err != nil {
				return err
			}
			response, err := client.RunPlaybook(req)
			if err != nil {
				return err
			}
			ref := playbookRef(item)
			if !wait {
				logger.V(1).Infof("type=playbook_run_scheduled playbook=%s run_id=%s starts_at=%s", ref, response.RunID, response.StartsAt)
				return nil
			}
			logger.V(1).Infof("type=playbook_run_scheduled playbook=%s run_id=%s starts_at=%s", ref, response.RunID, response.StartsAt)
			summary, err := waitForRemotePlaybookRunWithInterval(cmd.ErrOrStderr(), client, response.RunID, pollInterval)
			if err != nil {
				return err
			}
			if err := PrintPlaybookActionResults(cmd.OutOrStdout(), summary); err != nil {
				return err
			}
			if summary.Run.Status != "completed" {
				return fmt.Errorf("playbook run status: %s", summary.Run.Status)
			}
			return nil
		},
	}
	clicky.BindAllFlags(cmd.Flags(), "format")
	clicky.SetGroupedUsage(cmd)
	for _, f := range hiddenFormatFlags {
		_ = cmd.Flags().MarkHidden(f)
	}
	cmd.Flags().BoolVar(&wait, "wait", true, "Wait for the playbook run to finish")
	cmd.Flags().DurationVar(&pollInterval, "poll-interval", 2*time.Second, "Polling interval used with --wait")
	cmd.Flags().StringVar(&configID, "config-id", "", "Config ID to run the playbook against")
	cmd.Flags().StringVar(&componentID, "component-id", "", "Component ID to run the playbook against")
	cmd.Flags().StringVar(&checkID, "check-id", "", "Check ID to run the playbook against")
	markRequiredPlaybookTargetFlags(cmd, targetReq)
	cmd.Flags().StringVarP(&paramFile, "params", "p", "", "YAML/JSON file containing parameters")
	for _, p := range params {
		if p.Name == "" || cmd.Flags().Lookup(p.Name) != nil {
			continue
		}
		value := fmt.Sprint(p.Default)
		values[p.Name] = &value
		cmd.Flags().StringVar(values[p.Name], p.Name, value, p.Description)
		if p.Required && !playbookParameterHasDefault(p) {
			_ = cmd.MarkFlagRequired(p.Name)
		}
	}
	return cmd
}

func cachedPlaybookParamArgs(cmd *cobra.Command, params []clientapi.PlaybookParameter, values map[string]*string) ([]string, error) {
	args := make([]string, 0, len(values))
	for _, p := range params {
		value := ""
		if values[p.Name] != nil {
			value = *values[p.Name]
		}
		if p.Required && !playbookParameterHasDefault(p) && strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("missing required parameter: --%s", p.Name)
		}
		if cmd.Flags().Changed(p.Name) && strings.TrimSpace(value) != "" {
			args = append(args, p.Name+"="+value)
		}
	}
	return args, nil
}

func playbookParameterHasDefault(p clientapi.PlaybookParameter) bool {
	return strings.TrimSpace(p.Default) != ""
}

func playbookParametersFromItem(item clientapi.PlaybookListItem) []clientapi.PlaybookParameter {
	if len(item.Parameters) == 0 {
		return nil
	}
	var params []clientapi.PlaybookParameter
	_ = json.Unmarshal(item.Parameters, &params)
	return params
}

type playbookTargetRequirement struct {
	Config    bool
	Component bool
	Check     bool
}

func playbookTargetRequirementFromItem(item clientapi.PlaybookListItem) playbookTargetRequirement {
	if len(item.Spec) == 0 {
		return playbookTargetRequirement{}
	}
	var spec clientapi.PlaybookSpecSummary
	if err := json.Unmarshal(item.Spec, &spec); err != nil {
		return playbookTargetRequirement{}
	}
	return playbookTargetRequirement{
		Config:    len(spec.Configs) > 0,
		Component: len(spec.Components) > 0,
		Check:     len(spec.Checks) > 0,
	}
}

func (r playbookTargetRequirement) any() bool {
	return r.Config || r.Component || r.Check
}

func (r playbookTargetRequirement) count() int {
	count := 0
	if r.Config {
		count++
	}
	if r.Component {
		count++
	}
	if r.Check {
		count++
	}
	return count
}

func (r playbookTargetRequirement) flagNames() []string {
	var flags []string
	if r.Config {
		flags = append(flags, "--config-id")
	}
	if r.Component {
		flags = append(flags, "--component-id")
	}
	if r.Check {
		flags = append(flags, "--check-id")
	}
	return flags
}

func markRequiredPlaybookTargetFlags(cmd *cobra.Command, req playbookTargetRequirement) {
	if req.count() != 1 {
		return
	}
	if req.Config {
		_ = cmd.MarkFlagRequired("config-id")
	}
	if req.Component {
		_ = cmd.MarkFlagRequired("component-id")
	}
	if req.Check {
		_ = cmd.MarkFlagRequired("check-id")
	}
}

func validatePlaybookTargetFlags(item clientapi.PlaybookListItem, req playbookTargetRequirement, configID, componentID, checkID string) error {
	if !req.any() {
		return nil
	}
	ref := playbookRef(item)
	if configID == "" && componentID == "" && checkID == "" {
		flags := req.flagNames()
		if len(flags) == 1 {
			return fmt.Errorf("%s is required for playbook %q", flags[0], ref)
		}
		return fmt.Errorf("one of %s is required for playbook %q", strings.Join(flags, ", "), ref)
	}
	if configID != "" && !req.Config {
		return fmt.Errorf("--config-id is not valid for playbook %q; use %s", ref, strings.Join(req.flagNames(), ", "))
	}
	if componentID != "" && !req.Component {
		return fmt.Errorf("--component-id is not valid for playbook %q; use %s", ref, strings.Join(req.flagNames(), ", "))
	}
	if checkID != "" && !req.Check {
		return fmt.Errorf("--check-id is not valid for playbook %q; use %s", ref, strings.Join(req.flagNames(), ", "))
	}
	return nil
}

func formatCachedPlaybookLong(item clientapi.PlaybookListItem, params []clientapi.PlaybookParameter) string {
	var b strings.Builder
	if item.Description != "" {
		b.WriteString(item.Description)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Playbook: %s\n", playbookRef(item))
	if item.ID.String() != "" {
		fmt.Fprintf(&b, "ID: %s\n", item.ID)
	}
	if len(params) > 0 {
		b.WriteString("\nParameters:\n")
		for _, p := range params {
			marker := " "
			if p.Required {
				marker = "*"
			}
			typ := string(p.Type)
			if typ == "" {
				typ = "text"
			}
			fmt.Fprintf(&b, "  %s --%s (%s)", marker, p.Name, typ)
			if p.Default != "" {
				fmt.Fprintf(&b, " [default: %s]", p.Default)
			}
			if p.Description != "" {
				fmt.Fprintf(&b, "\n      %s", p.Description)
			}
			b.WriteByte('\n')
		}
		b.WriteString("\n* = required")
	}
	return strings.TrimRight(b.String(), "\n")
}

func playbookRef(item clientapi.PlaybookListItem) string {
	if item.Namespace == "" {
		return item.Name
	}
	return item.Namespace + "/" + item.Name
}
