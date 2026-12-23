package toolenv

import (
	"context"

	shared "github.com/colony-2/c2j-packages/toolenv"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/metricsruntime"
	"github.com/colony-2/c2j/pkg/secrets"
)

func (m *Manager) shared() *shared.Manager {
	return &shared.Manager{Root: m.Root}
}

func (t Tool) sharedArtifact() shared.Tool {
	return shared.Tool{Reference: t.Reference, Bin: t.Bin, Executables: t.Executables, Main: t.Main, Identity: t.Identity, Nix: t.Nix}
}

func (m *Manager) prepareSharedNative(ctx context.Context, tools []Tool) (*nativeEnvironment, *NativeDiagnostic, error) {
	artifacts := make([]shared.Tool, 0, len(tools))
	for _, tool := range tools {
		artifacts = append(artifacts, tool.sharedArtifact())
	}
	finish := metricsruntime.Component(ctx, "environment", "native")
	native, diag, err := m.shared().PrepareNative(ctx, artifacts)
	if diag == nil {
		return (*nativeEnvironment)(native), nil, err
	}
	finish(err, diag.Outcome == "reused")
	return (*nativeEnvironment)(native), &NativeDiagnostic{Identity: diag.Identity, Outcome: diag.Outcome, WallMS: diag.WallMS}, err
}

func (m *Manager) preparePython(ctx context.Context, scopes []Scope, native *nativeEnvironment) (*PythonEnvironment, *PythonDiagnostic, error) {
	var request *execution.Python
	var scopeID string
	for _, scope := range scopes {
		if scope.Python != nil {
			request, scopeID = scope.Python, scope.ID
		}
	}
	if request == nil {
		return nil, nil, nil
	}
	finish := metricsruntime.Component(ctx, "environment", "python")
	result, diag, err := m.shared().PreparePython(ctx, request, (*shared.NativeEnvironment)(native))
	finish(err, diag != nil && diag.Outcome == "reused")
	redactor := secrets.RedactorFromContext(ctx)
	if diag == nil {
		return result, nil, err
	}
	for index, commandLog := range diag.CommandLogs {
		diag.CommandLogs[index] = redactor.Redact(commandLog)
	}
	return result, &PythonDiagnostic{Scope: scopeID, Outcome: diag.Outcome, WallMS: diag.WallMS,
		Requested: diag.Requested, Identity: diag.Identity, Executable: diag.Executable,
		Version: diag.Version, Resolved: diag.Resolved, CommandLogs: diag.CommandLogs}, err
}
