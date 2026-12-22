package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/spf13/cobra"
)

func newJobCancelCmd(uri *string, embed, jsonOutput *bool) *cobra.Command {
	var successor string
	command := &cobra.Command{
		Use:     "cancel OLD --superseded-by NEW",
		Short:   "Cancel an existing remote job and confirm its successor link",
		Example: "  c2j job cancel OLD --superseded-by NEW",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			old := args[0]
			if !defaults.IsExactJobSegment(old) || !defaults.IsExactJobSegment(successor) {
				return fmt.Errorf("OLD and --superseded-by NEW must be nonblank exact job IDs: %s", defaults.ExactJobSegmentForm)
			}
			if old == successor {
				return fmt.Errorf("OLD and --superseded-by NEW must be different jobs")
			}
			_, inTask, err := jobcontext.CurrentFromEnv(os.Getenv)
			if err != nil {
				return err
			}
			_, hasBroker, err := jobcontext.ChildJobBrokerFromEnv(os.Getenv)
			if err != nil {
				return err
			}
			if inTask || hasBroker {
				return fmt.Errorf("linked cancellation is unavailable in task context; use an authorized remote JobDB connection outside the task")
			}
			if *embed {
				return fmt.Errorf("linked cancellation requires remote JobDB; --embed is not supported")
			}
			ctx := cmd.Context()
			target, err := defaults.ResolveExactJobDBTarget(ctx, "", *uri)
			if err != nil {
				return err
			}
			if target.Embedded || target.TenantID == "" {
				return fmt.Errorf("linked cancellation requires a remote JobDB URI with a tenant path")
			}
			if !defaults.IsExactJobSegment(target.TenantID) {
				return fmt.Errorf("linked cancellation requires an exact tenant ID: %s", defaults.ExactJobSegmentForm)
			}
			if strings.TrimSpace(os.Getenv("JOBDB_BEARER_TOKEN")) == "" {
				return fmt.Errorf("linked cancellation requires JOBDB_BEARER_TOKEN")
			}
			handle, err := swfruntime.Open(ctx, target.RuntimeURL)
			if err != nil {
				return err
			}
			defer handle.Cleanup()

			oldKey := jobdb.JobKey{TenantId: target.TenantID, JobId: old}
			newKey := jobdb.JobKey{TenantId: target.TenantID, JobId: successor}
			for _, key := range []jobdb.JobKey{oldKey, newKey} {
				if _, err := handle.Runtime.GetJob(ctx, key); err != nil {
					return fmt.Errorf("resolve exact job %q in tenant %q: %w", key.JobId, key.TenantId, err)
				}
			}
			deliveryUncertain, cancelErr := handle.CancelLinkedJob(ctx, jobdb.CancelJobRequest{JobKey: oldKey, Superseded: successor})
			if errors.Is(cancelErr, jobdb.ErrJobSupersessionUnsupported) {
				return fmt.Errorf("job supersession is unsupported by this remote: %w", cancelErr)
			}
			if cancelErr != nil && !deliveryUncertain {
				return fmt.Errorf("linked cancellation of %q failed: %w", old, cancelErr)
			}
			readback, err := handle.ReadLinkedCancel(ctx, oldKey, successor)
			switch {
			case err != nil:
				return fmt.Errorf("linked cancellation outcome unconfirmed for %q: exact readback failed: %w", old, errors.Join(err, cancelErr))
			case readback == swfruntime.LinkCompletedFirst:
				return fmt.Errorf("job %q completed before it could be cancelled; no successor link was made", old)
			case readback != swfruntime.LinkConfirmed:
				return fmt.Errorf("linked cancellation outcome unconfirmed for %q: exact readback did not show successor %q", old, successor)
			}
			if *jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"tenant_id": target.TenantID, "job_id": old, "superseded_by": successor})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Confirmed job %q in tenant %q is superseded by %q.\n", old, target.TenantID, successor)
			return err
		},
	}
	command.Flags().StringVar(&successor, "superseded-by", "", "Exact ID of the existing successor job (required)")
	return command
}
