package recipejob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	recipeartifacts "github.com/colony-2/c2j/pkg/artifacts"
	"github.com/colony-2/c2j/pkg/contextual"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/executioncatalog"
	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/jobcontext"
	"github.com/colony-2/c2j/pkg/jobref"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/starter"
	"github.com/colony-2/c2j/pkg/worker/compiler"
	"github.com/colony-2/c2j/pkg/workflowctl"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

type BuildStartJobRequest struct {
	BaseCatalog           *executioncatalog.Policy
	AvailableAt           *time.Time
	Dependencies          []jobdb.Dependency
	ExecutionRequirements execution.Requirements
	TenantID              string
	GoalID                string
	JobID                 string
	Target                ResolvedTarget
	Recipe                string
	Config                jobconfig.Values
	Inputs                map[string]interface{}
	Artifacts             []jobdb.Artifact
	ArtifactRefs          []recipeartifacts.Ref
	Parent                *jobcontext.Parent
	SubmittedAt           *time.Time
}

type Submitter interface {
	SubmitJobRef(ctx context.Context, job jobdb.SubmitJob) (jobref.Ref, error)
}

func BuildStartJob(req BuildStartJobRequest) (workflowctl.StartJob, error) {
	if req.GoalID != "" {
		return workflowctl.StartJob{}, fmt.Errorf("goal selection is unsupported; submit an independent job")
	}
	for _, dep := range req.Dependencies {
		if dep.Target.GoalID != "" {
			return workflowctl.StartJob{}, fmt.Errorf("goal dependencies are unsupported; select an exact job")
		}
	}

	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return workflowctl.StartJob{}, fmt.Errorf("tenant ID is required")
	}

	repositorySource := strings.TrimSpace(req.Target.RepositorySource)
	if repositorySource == "" {
		return workflowctl.StartJob{}, fmt.Errorf("target repository source is required")
	}
	normalizedRepositorySource, err := compiler.NormalizeGitRepositorySource(repositorySource)
	if err != nil {
		return workflowctl.StartJob{}, err
	}
	repositorySource = normalizedRepositorySource

	cellRepo := req.Target.CellRepo
	if cellRepo == "" {
		cellRepo = req.Target.RepositorySource
	}
	cellRepo, err = jobdb.NormalizeCellRepo(cellRepo)
	if err != nil {
		return workflowctl.StartJob{}, fmt.Errorf("target repository assertion: %w", err)
	}
	defaultRef := strings.TrimSpace(req.Target.DefaultRef)
	if defaultRef == "" {
		defaultRef = compiler.DefaultRecipeRef
	}

	cellName := strings.TrimSpace(req.Target.CellName)
	if err := jobdb.ValidateCellName(cellName); err != nil {
		return workflowctl.StartJob{}, fmt.Errorf("target cell name: %w", err)
	}

	recipeName := strings.TrimSpace(req.Recipe)
	if recipeName == "" {
		recipeName = compiler.DefaultRecipeName
	}
	if err := compiler.ValidateRecipeSelector(recipeName); err != nil {
		return workflowctl.StartJob{}, err
	}

	submittedAt := time.Now().UTC()
	if req.SubmittedAt != nil {
		submittedAt = req.SubmittedAt.UTC()
	}

	initial, err := execution.Initial(nil, false, req.ExecutionRequirements)
	if err != nil {
		return workflowctl.StartJob{}, err
	}
	var availableAt *time.Time
	if req.AvailableAt != nil {
		instant := req.AvailableAt.UTC()
		availableAt = &instant
	}
	return workflowctl.StartJob{
		AvailableAt:     availableAt,
		Cell:            cellName,
		CellRepo:        cellRepo,
		Dependencies:    append([]jobdb.Dependency(nil), req.Dependencies...),
		Execution:       &initial,
		LiteralPackages: execution.LiteralPackages(req.ExecutionRequirements),
		TenantId:        tenantID,
		JobID:           strings.TrimSpace(req.JobID),
		RecipeName:      recipeName,
		Config:          req.Config,
		Inputs:          req.Inputs,
		Artifacts:       append([]jobdb.Artifact(nil), req.Artifacts...),
		ArtifactRefs:    append([]recipeartifacts.Ref(nil), req.ArtifactRefs...),
		Parent:          cloneParent(req.Parent),
		JobContext: contextual.JobContext{
			CellResolution: req.Target.CellResolution,
			Workflow: contextual.WorkflowContext{
				CellName:  cellName,
				ProjectId: tenantID,
			},
			GitBase: contextual.GitBaseContext{
				BaseRepo: repositorySource,
				BaseRef:  defaultRef,
			},
			RecipeSource: contextual.RecipeSourceContext{
				Repo: repositorySource,
				Ref:  defaultRef,
			},
		},
		GitRef:      defaultRef,
		SubmittedAt: &submittedAt,
		InputHash:   InputHash(req.Inputs),
	}, nil
}

func cloneParent(parent *jobcontext.Parent) *jobcontext.Parent {
	if parent == nil {
		return nil
	}
	out := *parent
	return &out
}

func SubmitRecipeJob(ctx context.Context, req BuildStartJobRequest, submitter Submitter, recipes ...recipe.Recipe) (jobref.Ref, error) {
	start, err := BuildStartJob(req)
	if err != nil {
		return jobref.Ref{}, err
	}
	if req.BaseCatalog != nil {
		ctx = executioncatalog.WithPolicy(ctx, *req.BaseCatalog)
	}
	return starter.StartRecipeJob(ctx, start, submitter, recipes...)
}

func InputHash(inputs map[string]interface{}) string {
	if len(inputs) == 0 {
		return ""
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
