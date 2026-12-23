package workflowctl

import (
	"context"
	"time"

	packages "github.com/colony-2/c2j-packages"
	recipeartifacts "github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
)

type WorkflowControl interface {
	StartJob(ctx context.Context, req StartJob) (jobref.Ref, error)
	Cancel(ctx context.Context, jobKey jobdb.JobKey) error
	ListJobs(ctx context.Context, request jobdb.ListJobsRequest) (jobs []JobItem, nextPage string, err error)
	CompleteTask(ctx context.Context, jobKey jobdb.JobKey, taskOrdinal int64, hash string, data any) error
	GetWaitingTask(ctx context.Context, jobKey jobdb.JobKey) (TaskHandle, error)
	GetArtifactLazy(ctx context.Context, tenantId string, key jobdb.ArtifactKey) jobdb.Artifact
	JobResult(ctx context.Context, key jobdb.JobKey) (jobdb.JobData, error)
}

type JobInspector interface {
	InspectJob(ctx context.Context, key jobdb.JobKey) (JobInspection, error)
}

type JobInspection struct {
	BlockingWait *jobdb.DependencyWaitInfo
	GoalID       string
	// Deprecated: empty in current views; retained for historical JSON decoding.
	OtherGoalIDs   []string
	JobKey         jobdb.JobKey
	JobStatus      jobdb.JobStatus
	Terminal       bool
	Status         string
	FailureKind    string
	FailureMessage string
	Output         jobdb.JobData
	StartedAt      time.Time
	FinishedAt     time.Time
}

const ExecutionHookPolicyVersion = 1
const OwnerHookBindingVersion = 1
const StatusHistoryVersion = 1

type StartJob struct {
	JobSemanticsVersion  int                        `json:"job_semantics_version,omitempty"`
	HookPolicyVersion    int                        `json:"hook_policy_version,omitempty"`
	HookBindingVersion   int                        `json:"hook_binding_version,omitempty"`
	HookOwnerBase        *contextual.GitBaseContext `json:"hook_owner_base,omitempty"`
	StatusHistoryVersion int                        `json:"status_history_version,omitempty"`
	// AvailableAt is an earliest execution instant, resolved before preparation.
	AvailableAt *time.Time `json:"available_at,omitempty"`
	// Title labels the job metadata without adding a recipe input.
	Title           string                 `json:"title,omitempty"`
	Cell            string                 `json:"cell"`
	CellRepo        string                 `json:"cell_repo,omitempty"`
	Dependencies    []jobdb.Dependency     `json:"dependencies,omitempty"`
	Execution       *execution.Submission  `json:"execution,omitempty"`
	LiteralPackages *packages.Declaration  `json:"-"`
	TenantId        string                 `json:"tenantId"`
	JobID           string                 `json:"job_id,omitempty"`
	RecipeName      string                 `json:"recipe"`
	Config          jobconfig.Values       `json:"config,omitempty"`
	Inputs          map[string]interface{} `json:"inputs,omitempty"`
	Artifacts       []jobdb.Artifact       `json:"-"`
	ArtifactRefs    []recipeartifacts.Ref  `json:"artifact_refs,omitempty"`
	JobContext      contextual.JobContext  `json:"context,omitempty"`
	Parent          *jobcontext.Parent     `json:"parent,omitempty"`
	GitRef          string                 `json:"git,omitempty"`
	SubmittedAt     *time.Time             `json:"submitted_at,omitempty"`
	InputHash       string                 `json:"input_hash,omitempty"`
	retiredGoal     bool
}

type JobItem struct {
	// Deprecated: compact listings leave TaskData nil. Use GetWaitingTask explicitly.
	TaskData jobdb.TaskData
	jobdb.JobSummary
}

type TaskHandle = jobworkflow.TaskHandle
