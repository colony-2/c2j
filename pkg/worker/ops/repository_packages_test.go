package ops

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/pkg/git/gitstate"
	coreops "github.com/colony-2/c2j/pkg/ops"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/toolenv"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestSharedPackageSetupIgnoresPreinstalledReport(t *testing.T) {
	for _, report := range []string{"", `["uv:authorized-probe==1"]`} {
		t.Run(report, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("PULSE_PREINSTALLED_PACKAGES", report)
			t.Setenv("C2J_TOOL_CACHE_DIR", t.TempDir())
			shim := `#!/bin/sh
set -eu
test "$*" = 'tool install -- authorized-probe==1'
mkdir -p "$UV_TOOL_BIN_DIR"
printf '#!/bin/sh\nprintf "locally installed\\n"\n' > "$UV_TOOL_BIN_DIR/authorized-probe"
chmod +x "$UV_TOOL_BIN_DIR/authorized-probe"
`
			require.NoError(t, os.WriteFile(filepath.Join(bin, "uv"), []byte(shim), 0700))
			ctx := celltest.Context(t.Context())
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, ".c2"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".c2/config.yaml"), []byte("packages: ['uv:authorized-probe==1']\n"), 0600))
			var invocation ActivityInvocationRequest
			require.NoError(t, InstallWorkspaceInvocation(ctx, &invocation, ToolSetupRequest{}, root, PrepareTools))
			require.True(t, invocation.Setup.Environment.Ready())
			require.Equal(t, "prepared", invocation.Setup.Diagnostics.Tools[0].Outcome)
			out, _, err := process.ExecuteProcess(invocation.Setup.Environment.Bind(ctx), process.RunRequest{Command: []string{"authorized-probe"}})
			require.NoError(t, err)
			require.Equal(t, "locally installed\n", string(out))
		})
	}
}

func TestRepositoryPackageScopePrecedesExistingScopes(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".c2"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".c2/config.yaml"), []byte("packages: [uv:repo==1]"), 0600))
	inv := ActivityInvocationRequest{}
	req := ToolSetupRequest{Scopes: []toolenv.Scope{{ID: "recipe", Packages: []string{"uv:repo==2"}}, {ID: "op", Packages: []string{"uv:repo==3"}}}}
	err := InstallWorkspaceInvocation(celltest.Context(context.Background()), &inv, req, root, func(_ context.Context, got ToolSetupRequest) ToolSetupResult {
		require.Equal(t, []toolenv.Scope{{ID: "repository:root", Packages: []string{"uv:repo==1"}}, req.Scopes[0], req.Scopes[1]}, got.Scopes)
		return ToolSetupResult{}
	})
	require.NoError(t, err)
	require.Len(t, req.Scopes, 2)
	require.Equal(t, []string{"uv:repo==1"}, inv.Setup.Diagnostics.Repository.Packages)
}

func TestRepositoryOnlyPreparationFailureAttachesDiagnostics(t *testing.T) {
	for _, config := range []string{"packages: [42]", "packages: [unknown:tool]", "packages: [uv:tool==1]", "packages: [uv:tool==1]\nexecution: {resources: {memory: wrong}}", "packages: [uv:tool==1]\nexecution: {base: linux*}"} {
		t.Run(config, func(t *testing.T) {
			baseRepo, _, cleanup := setupGitRepo(t)
			defer cleanup()
			require.NoError(t, os.Mkdir(filepath.Join(baseRepo, ".c2"), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(baseRepo, ".c2/config.yaml"), []byte(config), 0600))
			// setupGitRepo uses real git; record the config in the input snapshot.
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", baseRepo}, args...)...)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
			git("add", ".")
			git("commit", "-m", "packages")
			manager := t.TempDir()
			installMarker := filepath.Join(manager, "installed")
			t.Setenv("C2J_PREPARATION_INSTALL_LOG", installMarker)
			require.NoError(t, os.WriteFile(filepath.Join(manager, "uv"), []byte("#!/bin/sh\ntouch \"$C2J_PREPARATION_INSTALL_LOG\"\necho simulated-install-failure >&2\nexit 9\n"), 0700))
			t.Setenv("PATH", manager+":"+os.Getenv("PATH"))
			t.Setenv("C2J_TOOL_CACHE_DIR", t.TempDir())
			reg := ActivityRegistration{Step: coreops.TaskStep{Invoke: func(coreops.OpDependencies, context.Context, map[string]any) (map[string]any, error) {
				t.Fatal("op body ran after setup failure")
				return nil, nil
			}}}
			worker := taskWorker{reg: reg, doer: &opExecutor{reg: reg, deps: coreops.NewServiceDepsBuilder().Build(), controller: gitstate.NewController(nil)}}
			inv := ActivityInvocationRequest{Input: map[string]any{}, GitTaskContext: gitstate.GlobalGitTaskContext{BaseRepo: baseRepo, BaseRef: "HEAD"}}
			tc := jobworkflow.NewTaskContext(jobdb.JobKey{TenantId: "test", JobId: "repo-failure"}, 1, nil, nil, nil)
			data, err := worker.RunTask(deniedTaskContext(t, tc), tc, jobdb.NewTaskDataOrPanic(inv))
			require.Error(t, err)
			if strings.Contains(config, "execution:") {
				_, markerErr := os.Stat(installMarker)
				require.True(t, os.IsNotExist(markerErr), "execution failure must precede installer")
			}
			require.NotNil(t, data)
			artifacts, err := data.GetArtifacts()
			require.NoError(t, err)
			found := false
			for _, artifact := range artifacts {
				if artifact.Name() != "_c2j/preparation.json" {
					continue
				}
				found = true
				b, err := artifact.Bytes(celltest.Context(context.Background()))
				require.NoError(t, err)
				var out ActivityInvocationOutput
				require.NoError(t, json.Unmarshal(b, &out))
				require.NotEmpty(t, out.Setup.Error)
				require.NotEmpty(t, out.Setup.Repository.Digest)
				require.Equal(t, ".c2/config.yaml", out.Setup.Repository.Path)
				require.NotEmpty(t, out.Setup.Repository.Scope)
				require.NotEmpty(t, out.Setup.Repository.Repository)
				require.NotEmpty(t, out.Setup.Repository.Snapshot)
				if strings.Contains(config, "memory: wrong") {
					require.Contains(t, out.Setup.Error, ".c2/config.yaml")
					require.Contains(t, out.Setup.Error, "memory")
				}
			}
			require.True(t, found)
		})
	}
}
