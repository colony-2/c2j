package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/spf13/cobra"
)

func newHooksCmd() *cobra.Command {
	root := &cobra.Command{Use: "hooks", Short: "Manage repository-local recipe hooks"}
	group := &cobra.Command{Use: "perms", Short: "Administer per-hook permissions in JobDB configuration"}
	root.AddCommand(group)
	var uri string
	var embed bool
	var jsonOutput bool
	group.PersistentFlags().StringVar(&uri, "jobdb", "", "JobDB URI selecting the tenant")
	group.PersistentFlags().BoolVar(&embed, "embed", false, "Use embedded JobDB")
	group.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Emit hook permissions as JSON")
	for _, operation := range []string{"add", "remove", "clear", "inherit", "set", "get", "list"} {
		var cell, commit, policy, expectedRevision string
		var tenant, all, submit, candidate, replace bool
		var names []string
		args := cobra.ExactArgs(1)
		use := operation + " HOOK"
		if operation == "list" {
			args = cobra.NoArgs
			use = operation
		}
		c := &cobra.Command{Use: use, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getenv(gitprofile.SocketEnv) != "" {
				return fmt.Errorf("hook permission management requires a provisioning context")
			}
			if all && (operation != "list" || tenant || cell != "") {
				return fmt.Errorf("--all-cells is exclusive and only supported by list")
			}
			if !all && (tenant == (cell != "")) {
				return fmt.Errorf("select exactly one of --tenant-wide or --cell")
			}
			if operation == "inherit" && tenant {
				return fmt.Errorf("inherit requires --cell")
			}
			hook := ""
			var err error
			if len(args) > 0 {
				hook, err = hookpolicy.Path(args[0])
				if err != nil {
					return err
				}
			}
			trust := hookpolicy.Trust{Mode: "candidate"}
			if operation == "add" {
				if candidate == (commit != "") {
					return fmt.Errorf("select exactly one of --trust-candidate-code or --candidate-commit")
				}
				if commit != "" {
					trust = hookpolicy.Trust{Mode: "commit", Commit: commit}
				}
			}
			var entry *hookpolicy.Entry
			if operation == "set" {
				if policy == "" {
					return fmt.Errorf("--policy-json is required")
				}
				raw := []byte(policy)
				if policy == "-" {
					raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 65537))
					if err != nil {
						return err
					}
				}
				if len(raw) > 65536 {
					return fmt.Errorf("policy entry exceeds size limit")
				}
				entry = &hookpolicy.Entry{}
				if err = hookpolicy.Decode(raw, entry); err != nil {
					return err
				}
				if err = entry.Validate(); err != nil {
					return err
				}
			}
			targetURI := uri
			if embed {
				targetURI = defaults.EmbedURL
			}
			target, err := defaults.ResolveJobDBTarget(cmd.Context(), "", targetURI)
			if err != nil {
				return err
			}
			if target.RuntimeURL == "" {
				return fmt.Errorf("--jobdb or configured JobDB endpoint is required")
			}
			h, err := swfruntime.Open(cmd.Context(), target.RuntimeURL)
			if err != nil {
				return err
			}
			defer h.Cleanup()
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			editor := hookpolicy.Editor{TenantAdmin: h.Configuration, CellAdmin: h.CellConfiguration}
			if all {
				return listAllHookPolicies(ctx, h.Runtime, editor, target.TenantID, cmd.OutOrStdout(), jsonOutput)
			}
			key := jobdb.CellKey{TenantID: target.TenantID}
			if cell != "" {
				resolved, err := cellref.ResolveTarget(ctx, cellref.Registry(h.Runtime, target.TenantID), cell, "")
				if err != nil {
					return err
				}
				key.CellID = resolved.CellID
				if key.CellID == "" {
					return fmt.Errorf("registered cell %q has no ID", cell)
				}
			}
			if operation == "get" || operation == "list" {
				var view hookpolicy.PolicyView
				if cell != "" {
					view, err = editor.ReadCellView(ctx, key)
				} else {
					view.Tenant, err = editor.ReadTenant(ctx, target.TenantID)
				}
				if err != nil {
					return err
				}
				return writeHookPolicies(cmd.OutOrStdout(), view, hook, jsonOutput)
			}

			var snapshot hookpolicy.PolicySnapshot
			if cell != "" {
				snapshot, err = editor.ReadCell(ctx, key)
			} else {
				snapshot, err = editor.ReadTenant(ctx, target.TenantID)
			}
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("expected-revision") && expectedRevision != snapshot.Revision {
				return fmt.Errorf("policy update failed; reread before retrying: %w", jobdb.ErrConfigurationRevisionMismatch)
			}
			result, err := editor.Apply(ctx, snapshot, hookpolicy.PolicyEdit{
				Hook: hook, Operation: operation, Secrets: names, SubmitJobs: submit, Trust: trust, Replace: replace, Entry: entry,
			})
			if errors.Is(err, jobdb.ErrConfigurationRevisionMismatch) {
				return fmt.Errorf("policy update failed; reread before retrying: %w", err)
			}
			if err != nil {
				return fmt.Errorf("policy update failed: %w", err)
			}
			return writeHookEdit(cmd.OutOrStdout(), result, operation, hook, jsonOutput)
		}}
		c.Flags().StringVar(&cell, "cell", "", "Registered cell name or alias (policy is stored by cell ID)")
		c.Flags().BoolVar(&tenant, "tenant-wide", false, "Edit this hook's tenant default across cells")
		if operation != "get" && operation != "list" {
			c.Flags().StringVar(&expectedRevision, "expected-revision", "", "Require the revision of the scope being edited")
		}
		if operation == "list" {
			c.Flags().BoolVar(&all, "all-cells", false, "List tenant defaults and all cell overrides")
		}
		if operation == "add" || operation == "remove" {
			c.Flags().StringArrayVar(&names, "secret", nil, "Exact secret name (repeatable)")
			c.Flags().BoolVar(&submit, "submit-jobs", false, "Select job submission permission")
		}
		if operation == "add" {
			c.Flags().BoolVar(&candidate, "trust-candidate-code", false, "Trust candidate code with selected capabilities")
			c.Flags().StringVar(&commit, "candidate-commit", "", "Require this full candidate commit SHA")
			c.Flags().BoolVar(&replace, "replace", false, "Replace an existing grant's trust condition")
		}
		if operation == "set" {
			c.Flags().StringVar(&policy, "policy-json", "", "Complete hook entry JSON, or - for stdin")
		}
		group.AddCommand(c)
	}
	return root
}

func listAllHookPolicies(ctx context.Context, registry jobdb.CellRuntime, editor hookpolicy.Editor, tenantID string, writer io.Writer, jsonOutput bool) error {
	tenant, err := editor.ReadTenant(ctx, tenantID)
	if err != nil {
		return err
	}
	if _, err := tenant.Document(); err != nil {
		return err
	}
	cells := []hookpolicy.PolicySnapshot{}
	request := jobdb.ListCellsRequest{TenantID: tenantID, State: "ALL"}
	for {
		page, err := registry.ListCells(ctx, request)
		if err != nil {
			return err
		}
		for _, cell := range page.Cells {
			local, err := editor.ReadCell(ctx, jobdb.CellKey{TenantID: tenantID, CellID: cell.ID})
			if err != nil {
				return err
			}
			if _, err := local.Document(); err != nil {
				return err
			}
			if local.Value != nil {
				cells = append(cells, local)
			}
		}
		if page.NextPageToken == "" {
			break
		}
		request.PageToken = page.NextPageToken
	}
	return writeAllHookPolicies(writer, tenant, cells, jsonOutput)
}
