package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	recipeops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestOutputSpoolSurvivesAttemptTeardown(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "success"
		if fail {
			name = "failure"
		}
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			t.Setenv("TMPDIR", temp)
			repo, hash, cleanupRepo := setupGitRepo(t)
			defer cleanupRepo()
			var paths recipeops.OperationPaths
			bodyError := errors.New("original operation error")
			reg := ActivityRegistration{Step: recipeops.TaskStep{
				Invoke: func(deps recipeops.OpDependencies, _ context.Context, _ map[string]any) (map[string]any, error) {
					paths = deps.(recipeops.OperationPathProvider).OperationPaths()
					require.NoError(t, os.WriteFile(filepath.Join(paths.Inbox, "temporary"), []byte("inbox"), 0600))
					filepathArtifact := filepath.Join(paths.WorktreePath, "generated")
					require.NoError(t, os.WriteFile(filepathArtifact, []byte("workspace output"), 0600))
					artifact, err := jobdb.NewArtifactFromFileNoCleanup("workspace.txt", filepathArtifact)
					require.NoError(t, err)
					deps.AddOutputArtifact(artifact)
					require.NoError(t, os.Symlink(filepathArtifact, filepath.Join(paths.Outbox, "outbox.txt")))
					if fail {
						return nil, bodyError
					}
					return map[string]any{}, nil
				},
			}}
			executor := opExecutor{deps: recipeops.NewServiceDepsBuilder().Build(), reg: reg, controller: gitstate.NewController(nil)}
			ctx := celltest.Context(t.Context())
			_, artifacts, err := executor.do(ctx, &jt{jobdb.JobKey{TenantId: "test", JobId: "job-spool"}}, ActivityInvocationRequest{
				Input: map[string]any{}, Const: true,
				GitTaskContext: gitstate.GlobalGitTaskContext{BaseRepo: repo, BaseRef: hash},
			}, nil)
			if fail {
				require.ErrorContains(t, err, bodyError.Error())
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, paths.Workdir)
			require.NoDirExists(t, paths.Workdir)
			spools, err := filepath.Glob(filepath.Join(temp, "c2j-worker-*", "spool-*"))
			require.NoError(t, err)
			require.Len(t, spools, 2)
			require.Len(t, artifacts, 2)
			for _, artifact := range artifacts {
				data, err := artifact.Bytes(ctx)
				require.NoError(t, err)
				require.Equal(t, "workspace output", string(data))
				require.NoError(t, artifact.Cleanup())
				require.NoError(t, artifact.Cleanup())
			}
			for _, spool := range spools {
				require.NoDirExists(t, spool)
			}
		})
	}
}
