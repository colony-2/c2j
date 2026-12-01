package childbroker

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/colony-2/c2j/pkg/gitprofile"

	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

func (s *Server) submitDescriptor(ctx context.Context, d starter.Descriptor) (SubmitResponse, error) {
	job, err := d.Request()
	if err != nil {
		return SubmitResponse{}, err
	}
	if job.JobType != starter.RecipeJobType || job.TenantId != s.current.TenantID {
		return SubmitResponse{}, jobdb.ErrLeasePermissionDenied
	}
	var start workflowctl.StartJob
	if err := json.Unmarshal(d.Input, &start); err != nil {
		return SubmitResponse{}, err
	}
	expectedParent := jobcontext.ParentFromCurrent(s.current)
	parent := start.Parent
	if parent == nil || !reflect.DeepEqual(*parent, expectedParent) || !reflect.DeepEqual(start.JobContext.GitProfile, gitprofile.InheritedSelection(s.executionContext)) {
		return SubmitResponse{}, jobdb.ErrLeasePermissionDenied
	}
	var meta starter.JobMetadata
	if err := json.Unmarshal(job.Metadata, &meta); err != nil {
		return SubmitResponse{}, err
	}
	if start.TenantId != job.TenantId || start.JobID != job.JobID || start.Cell != job.Cell || start.CellRepo != job.CellRepo || start.Parent == nil || start.Parent.JobID != s.current.JobID || start.Parent.TenantID != s.current.TenantID || meta.ParentJobID != s.current.JobID || meta.ParentInvocationHash != s.current.InvocationHash {
		return SubmitResponse{}, jobdb.ErrLeasePermissionDenied
	}
	ref, err := d.Submit(ctx, s.submitter)
	if err != nil {
		return SubmitResponse{}, err
	}
	s.record(ref, start, nil)
	return SubmitResponse{Cell: ref.Cell, CellID: ref.CellID, CellRepo: ref.CellRepo, TenantID: ref.TenantID, JobID: ref.JobID, Recipe: start.RecipeName}, nil
}

// SubmitPrepared publishes a prepared independent descriptor using
// the current invocation's original submission authority.
func SubmitPrepared(ctx context.Context, broker jobcontext.ChildJobBroker, d starter.Descriptor) (SubmitResponse, error) {
	job, err := d.Request()
	if err != nil {
		return SubmitResponse{}, err
	}
	return Submit(ctx, broker, SubmitRequest{Descriptor: &d, Start: workflowctl.StartJob{TenantId: job.TenantId, JobID: job.JobID}})
}
