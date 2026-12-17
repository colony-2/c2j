package gitstate

import (
	"github.com/colony-2/c2j/pkg/cellref"
	"github.com/colony-2/c2j/pkg/contextual"
)

// GlobalGitTaskContext contains machine-independent git context (serializable)
// This can be safely serialized and sent between machines
type GlobalGitTaskContext struct {
	Workspace        *contextual.WorkspaceContext     `json:"workspace,omitempty"`
	CellResolution   *cellref.Context                 `json:"cell_resolution,omitempty"`
	BaseRepo         string                           `json:"base_repo,omitempty"`
	BaseRef          string                           `json:"base_ref,omitempty"`
	ResolvedBaseHash string                           `json:"resolved_base_hash,omitempty"`
	RecipeSourceRepo string                           `json:"recipe_source_repo,omitempty"`
	RecipeSourceRef  string                           `json:"recipe_source_ref,omitempty"`
	PersistHash      string                           `json:"persist_hash,omitempty"`
	ParentRef        string                           `json:"parent_ref,omitempty"`
	ParentHash       string                           `json:"parent_hash,omitempty"`
	CellName         string                           `json:"cell_name,omitempty"`
	GitAuthor        string                           `json:"git_author,omitempty"`
	NodePath         string                           `json:"node_path,omitempty"`
	InvokeSeq        int64                            `json:"invoke_seq"`
	InvokeHash       string                           `json:"invoke_hash,omitempty"`
	InlineStack      []contextual.InlineBoundaryFrame `json:"inline_stack,omitempty"`
}

// NewGlobalGitTaskContext creates a GlobalGitTaskContext from TaskExecutionContext
func NewGlobalGitTaskContext(tec contextual.TaskExecutionContext) *GlobalGitTaskContext {
	var ws *contextual.WorkspaceContext
	if tec.Workspace != nil && tec.Workspace.ScopeID != "" {
		copy := *tec.Workspace
		ws = &copy
	}
	resolution := tec.CellResolution
	return &GlobalGitTaskContext{
		Workspace: ws, CellResolution: resolution,
		BaseRepo:         tec.GitTask.BaseRepo,
		BaseRef:          tec.GitTask.BaseRef,
		ResolvedBaseHash: tec.GitTask.ResolvedBaseHash,
		RecipeSourceRepo: tec.RecipeSource.Repo,
		RecipeSourceRef:  tec.RecipeSource.Ref,
		GitAuthor:        tec.GitTask.GitAuthor,
		PersistHash:      tec.GitTask.PersistHash,
		ParentHash:       tec.GitTask.ParentHash,
		ParentRef:        tec.GitTask.ParentRef,
		CellName:         tec.Workflow.CellName,
		NodePath:         tec.Invocation.NodePath,
		InvokeSeq:        tec.Invocation.InvokeSeq,
		InvokeHash:       tec.Invocation.Hash,
		InlineStack:      cloneInlineStack(tec.InlineStack),
	}
}

// GitTaskContext is used internally by workspace_controller
// Uses POINTER embedding to share the global context
type GitTaskContext struct {
	*GlobalGitTaskContext        // Pointer embedding - shares data with global context
	WorktreePath          string `json:"worktree_path,omitempty"`
	base                  *baseLease
}

// NewGitTaskContext creates a GitTaskContext from TaskExecutionContext
func NewGitTaskContext(tec contextual.TaskExecutionContext) *GitTaskContext {
	return &GitTaskContext{
		GlobalGitTaskContext: NewGlobalGitTaskContext(tec),
		WorktreePath:         tec.Environment.WorktreePath,
	}
}

// Keep ALL existing getter methods - controller and other code depends on them
func (c *GitTaskContext) GetBaseRepo() string         { return c.GlobalGitTaskContext.BaseRepo }
func (c *GitTaskContext) GetBaseRef() string          { return c.GlobalGitTaskContext.BaseRef }
func (c *GitTaskContext) GetResolvedBaseHash() string { return c.GlobalGitTaskContext.ResolvedBaseHash }
func (c *GitTaskContext) GetRecipeSourceRepo() string { return c.GlobalGitTaskContext.RecipeSourceRepo }
func (c *GitTaskContext) GetRecipeSourceRef() string  { return c.GlobalGitTaskContext.RecipeSourceRef }
func (c *GitTaskContext) GetPersistHash() string      { return c.GlobalGitTaskContext.PersistHash }
func (c *GitTaskContext) GetParentHash() string       { return c.GlobalGitTaskContext.ParentHash }
func (c *GitTaskContext) GetWorktreePath() string     { return c.WorktreePath }
func (c *GitTaskContext) GetCellName() string         { return c.GlobalGitTaskContext.CellName }
func (c *GitTaskContext) GetGitAuthor() string        { return c.GlobalGitTaskContext.GitAuthor }
func (c *GitTaskContext) GetNodePath() string         { return c.GlobalGitTaskContext.NodePath }
func (c *GitTaskContext) GetInvokeSeq() int64         { return c.GlobalGitTaskContext.InvokeSeq }
func (c *GitTaskContext) GetInvokeHash() string       { return c.GlobalGitTaskContext.InvokeHash }

func cloneInlineStack(in []contextual.InlineBoundaryFrame) []contextual.InlineBoundaryFrame {
	if len(in) == 0 {
		return nil
	}
	out := make([]contextual.InlineBoundaryFrame, len(in))
	copy(out, in)
	return out
}

func (c *GlobalGitTaskContext) GetWorkspaceCellName() string {
	if c.Workspace != nil && c.Workspace.Cell != "" {
		return c.Workspace.Cell
	}
	return c.CellName
}
