package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/recipejob"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/spf13/cobra"
)

func newJobDependencyCmd(uri *string, embed *bool) *cobra.Command {
	root := &cobra.Command{Use: "dependencies", Short: "Read recorded waits by exact job ID (JSON)"}
	read := func(cmd *cobra.Command, query func(recipejob.DependencyReader, string) (any, error)) error {
		_, inTask, err := jobcontext.CurrentFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		_, hasBroker, err := jobcontext.ChildJobBrokerFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		if inTask || hasBroker {
			return fmt.Errorf("dependency diagnostics are unavailable through the task broker; use an authorized JobDB connection outside the task")
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		address := *uri
		if *embed {
			address = "embed:///"
		}
		target, err := defaults.ResolveJobDBTarget(cmd.Context(), cwd, address)
		if err != nil {
			return err
		}
		handle, err := swfruntime.Open(cmd.Context(), target.RuntimeURL)
		if err != nil {
			return err
		}
		defer handle.Cleanup()
		value, err := query(handle.Runtime, target.TenantID)
		if err != nil {
			return err
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(value)
	}
	root.AddCommand(&cobra.Command{Use: "show CONSUMER WAIT", Short: "Show one recorded wait", Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return read(cmd, func(reader recipejob.DependencyReader, tenant string) (any, error) {
			return recipejob.GetDependencyWait(cmd.Context(), reader, jobdb.DependencyWaitKey{JobKey: jobdb.JobKey{TenantId: tenant, JobId: args[0]}, WaitID: args[1]})
		})
	}})
	for _, pending := range []bool{false, true} {
		var pageSize int
		var pageToken string
		var states []string
		use, short := "history CONSUMER", "List a consumer job's recorded waits"
		if pending {
			use, short = "pending TARGET", "List pending waits on a target job"
		}
		command := &cobra.Command{Use: use, Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			return read(cmd, func(reader recipejob.DependencyReader, tenant string) (any, error) {
				request := jobdb.ListDependencyWaitsRequest{TenantId: tenant, PageSize: pageSize, PageToken: pageToken}
				if pending {
					request.Target = &jobdb.DependencyTarget{JobID: args[0]}
				} else {
					request.ConsumerJobID = args[0]
					for _, state := range states {
						request.States = append(request.States, jobdb.DependencyState(strings.ToUpper(state)))
					}
				}
				return recipejob.ListDependencyWaits(cmd.Context(), reader, request)
			})
		}}
		command.Flags().IntVar(&pageSize, "page-size", 100, "Page size (maximum 200)")
		command.Flags().StringVar(&pageToken, "page-token", "", "Opaque cursor; keep tenant and filters unchanged")
		if !pending {
			command.Flags().StringSliceVar(&states, "state", nil, "Filter by wait state")
		}
		root.AddCommand(command)
	}
	return root
}
