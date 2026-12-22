package submitjob

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/colony-2/c2j/cmd/c2j/internal/defaults"
	"github.com/colony-2/c2j/cmd/c2j/internal/swfruntime"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/segmentio/ksuid"
)

func (opts Options) superseding() bool {
	return opts.SupersedeSet || opts.Supersede != ""
}

func (opts *Options) completeSupersession() error {
	switch {
	case opts.RunAfterSubmit:
		return fmt.Errorf("--supersede cannot be combined with --run")
	case opts.RequestFileSet || opts.RequestFile != "":
		return fmt.Errorf("--supersede cannot be combined with --request-file")
	case opts.ReplayFileSet || opts.ReplayFile != "":
		return fmt.Errorf("--supersede cannot be combined with --replay")
	}
	if !defaults.IsExactJobSegment(opts.Supersede) {
		return fmt.Errorf("--supersede requires a nonblank exact OLD job ID: %s", defaults.ExactJobSegmentForm)
	}
	if opts.JobID == "" && !opts.JobIDSet {
		opts.JobID = ksuid.New().String()
	}
	if !defaults.IsExactJobSegment(opts.JobID) {
		return fmt.Errorf("--supersede requires a nonblank exact NEW job ID: %s", defaults.ExactJobSegmentForm)
	}
	if opts.JobID == opts.Supersede {
		return fmt.Errorf("--supersede OLD and the NEW job ID must be different jobs")
	}
	return nil
}

func resolveSupersessionRoute(ctx context.Context, opts *Options) (*submissionRoute, error) {
	_, inTask, err := jobcontext.CurrentFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	_, hasBroker, err := jobcontext.ChildJobBrokerFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if inTask || hasBroker || strings.TrimSpace(os.Getenv(jobcontext.CurrentContextVersionEnv)) != "" {
		return nil, fmt.Errorf("--supersede is unavailable in task or child job broker context")
	}
	target, err := defaults.ResolveExactJobDBTarget(ctx, opts.WorkingDir, opts.JobDBURI)
	if err != nil {
		return nil, err
	}
	if target.Embedded || target.TenantID == "" {
		return nil, fmt.Errorf("--supersede requires a remote JobDB URI with a tenant path; --embed is not supported")
	}
	if !defaults.IsExactJobSegment(target.TenantID) {
		return nil, fmt.Errorf("--supersede requires an exact tenant ID: %s", defaults.ExactJobSegmentForm)
	}
	if strings.TrimSpace(os.Getenv("JOBDB_BEARER_TOKEN")) == "" {
		return nil, fmt.Errorf("--supersede requires JOBDB_BEARER_TOKEN")
	}
	opts.JobDBURI, opts.SWFURL, opts.TenantID = target.URI, target.RuntimeURL, target.TenantID
	return &submissionRoute{}, nil
}

func preflightSupersession(ctx context.Context, handle *swfruntime.Handle, opts Options) (finished bool, err error) {
	info, err := handle.Runtime.GetJob(ctx, jobdb.JobKey{TenantId: opts.TenantID, JobId: opts.Supersede})
	if err != nil {
		return false, fmt.Errorf("resolve exact OLD job %q in tenant %q: %w", opts.Supersede, opts.TenantID, err)
	}
	switch info.Status {
	case jobdb.JobStatusCompleted, jobdb.JobStatusCancelled:
		return true, nil
	case jobdb.JobStatusReady, jobdb.JobStatusExpired, jobdb.JobStatusPendingJobs, jobdb.JobStatusAwaitingFuture, jobdb.JobStatusActive, jobdb.JobStatusCrashConcern:
		return false, nil
	default:
		return false, fmt.Errorf("cannot supersede OLD job %q with unknown status %q", opts.Supersede, info.Status)
	}
}

type supersessionResult struct {
	OldJobID string `json:"old_job_id"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
	message  string
}

func supersedeAfterSubmit(ctx context.Context, handle *swfruntime.Handle, newKey jobdb.JobKey, oldID string, oldFinished bool) (supersessionResult, error) {
	outcome := supersessionResult{OldJobID: oldID}
	if oldFinished {
		outcome.Status, outcome.Reason = "skipped", "old_already_finished"
		outcome.message = fmt.Sprintf("Job %q was already finished; no cancellation was attempted.", oldID)
		return outcome, nil
	}
	if _, err := handle.Runtime.GetJob(ctx, newKey); err != nil {
		outcome.Status, outcome.Reason = "failed", "successor_read_failed"
		return outcome, fmt.Errorf("cannot read exact successor %q; no cancellation was attempted: %w", newKey.JobId, err)
	}
	oldKey := jobdb.JobKey{TenantId: newKey.TenantId, JobId: oldID}
	failure, cancelErr := handle.CancelLinkedSubmission(ctx, jobdb.CancelJobRequest{
		JobKey: oldKey, Superseded: newKey.JobId, Reason: fmt.Sprintf("Superseded by job %q.", newKey.JobId),
	})
	if failure != "" {
		outcome.Status, outcome.Reason = "failed", failure
		return outcome, cancelErr
	}
	readback, err := handle.ReadLinkedCancel(ctx, oldKey, newKey.JobId)
	switch {
	case err != nil:
		outcome.Status, outcome.Reason = "unconfirmed", "readback_failed"
		return outcome, fmt.Errorf("supersession of %q by %q unconfirmed: exact readback failed: %w", oldID, newKey.JobId, errors.Join(err, cancelErr))
	case readback == swfruntime.LinkConfirmed:
		outcome.Status = "confirmed"
		outcome.message = fmt.Sprintf("Confirmed job %q is superseded by %q.", oldID, newKey.JobId)
		return outcome, nil
	case readback == swfruntime.LinkCompletedFirst:
		outcome.Status, outcome.Reason = "skipped", "old_completed_first"
		outcome.message = fmt.Sprintf("Job %q completed before cancellation; no successor link was made.", oldID)
		return outcome, nil
	default:
		outcome.Status, outcome.Reason = "unconfirmed", "successor_not_confirmed"
		return outcome, fmt.Errorf("supersession of %q by %q unconfirmed: exact readback did not show the successor", oldID, newKey.JobId)
	}
}
