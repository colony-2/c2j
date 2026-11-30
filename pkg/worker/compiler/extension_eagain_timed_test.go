package compiler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/c2j/internal/extensioneagain"
	"github.com/colony-2/c2j/pkg/execution"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/colony-2/c2j/pkg/ops/process"
	"github.com/colony-2/c2j/pkg/worker/commandop"
	"github.com/colony-2/jobdb/pkg/jobdb"
	jobdbcelltest "github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	wf "github.com/colony-2/jobdb/pkg/workflow"
	"github.com/stretchr/testify/require"
)

func TestExtensionEAGAINTimedLocalSelector(t *testing.T) {
	if !process.CheckedTreeCleanupSupported {
		t.Skip("timed control requires checked process-tree cleanup")
	}
	withRegisteredOps(t, extops.GetExecutionOp(), commandop.GetOp())
	t.Setenv("C2J_ENABLE_EXTENSION_EAGAIN_TIMED", "2")
	for _, mode := range []string{"persist", "abandon", "expired", "queued_expired", "cancel_parked", "cancel_queued"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			repo := filepath.Join(t.TempDir(), "repo")
			workspaceRepo(t, repo, "source")
			log := filepath.Join(t.TempDir(), "launches")
			dependentLog := filepath.Join(t.TempDir(), "dependent")
			controlMode, cutoffDelta := mode, "+ 90 seconds"
			switch mode {
			case "expired":
				controlMode, cutoffDelta = "persist", "+ 2 seconds"
			case "queued_expired":
				controlMode, cutoffDelta = "persist", "+ 16 seconds"
			case "cancel_parked", "cancel_queued":
				controlMode = "persist"
			}
			commitHookFile(t, repo, "ops/timed/op.yaml", fmt.Sprintf(`name: timed
shell: sh
run: |
  set -eu
  payload=$(cat)
  root=$(printf '%%s' "$payload" | jq -er '.root')
  outbox="$(dirname "$root")/outbox"
  test "$C2J_EXTENSION_EAGAIN_TIMED_VERSION" = 2
  printf '%%s\n' "$outbox" >> %q
  if [ -z "${C2J_EXTENSION_EAGAIN_RESUME:-}" ]; then
    printf 'marker\000bytes' > "$outbox/marker"
    failed=$(date -u +%%Y-%%m-%%dT%%H:%%M:%%S.%%NZ)
    cutoff=$(date -u -d %q +%%Y-%%m-%%dT%%H:%%M:%%S.%%NZ)
    case %q in
      persist)
        id=$(sha256sum "$outbox/marker"); id=${id%%%% *}
        printf '{"eagain":{"version":2,"mode":"persist","failed_at":"%%s","retry_before":"%%s","next_inputs":{"cursor":"resumed"},"checkpoint_id":"%%s"}}' "$failed" "$cutoff" "$id" ;;
      abandon)
        printf '{"eagain":{"version":2,"mode":"abandon","failed_at":"%%s","retry_before":"%%s"}}' "$failed" "$cutoff" ;;
    esac
    exit 77
  fi
  case %q in
    persist)
      case "$payload" in *'"cursor":"resumed"'*) ;; *) exit 51 ;; esac
      printf 'marker\000bytes' | cmp - "$outbox/marker"
      id=$(sha256sum "$outbox/marker"); id=${id%%%% *}
      case "$C2J_EXTENSION_EAGAIN_RESUME" in *"$id"*) ;; *) exit 52 ;; esac ;;
    abandon)
      case "$payload" in *'"cursor":"original"'*) ;; *) exit 53 ;; esac
      test ! -e "$outbox/marker"
      case "$C2J_EXTENSION_EAGAIN_RESUME" in *checkpoint_id*) exit 54 ;; esac ;;
    expired|queued_expired|cancel_parked|cancel_queued) exit 55 ;;
  esac
  printf '{"output":{"done":true}}'
env: {C2J_EXTENSION_EAGAIN_TIMED_VERSION: forged, C2J_EXTENSION_EAGAIN_RESUME: forged}
input_schema: {type: object, properties: {root: {type: string}, cursor: {type: string}}, required: [root, cursor]}
output_schema: {type: object, required: [done]}
`, log, cutoffDelta, controlMode, mode))
			ctx := celltest.Context(context.Background())
			config := sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: jobdbcelltest.UnrestrictedProjects{}}
			runtime, err := sqlite.NewFromConfig(ctx, config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, runtime.Close(ctx)) })
			key := submitGitLifecycle(t, runtime, repo, fmt.Sprintf(`id: git-lifecycle
workspace: {cell: test, ref: main}
sequence:
  - id: timed
    op: ./ops/timed
    inputs: {root: '${{ context.environment.op.worktree_path }}', cursor: original}
  - id: dependent
    op: command_execution
    inputs:
      env: {MARKER: %q}
      run: 'touch "$MARKER"'
outputs: {result: '${{ sequence.timed.outputs }}'}
`, dependentLog))
			allocation := execution.Allocation{SchemaVersion: 2}
			out, err := runNegotiatingRecipe(t, runtime, key, allocation, false)
			require.NoError(t, err)
			require.Equal(t, wf.JobRunSuspended, out.Status, "%v", out.JobError)
			info, err := runtime.GetJob(ctx, key)
			require.NoError(t, err)
			require.Contains(t, string(info.ClientPayload), "extension_eagain_timed")
			chapters, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
			require.NoError(t, err)
			require.NotEmpty(t, chapters)
			checkpoint := chapters[len(chapters)-1]
			committed, err := jobdb.DecodeExecutionRecord(checkpoint.Body.(jobdb.ExecutionChapter).Record)
			require.NoError(t, err)
			require.Equal(t, "checkpoint", committed.Kind)
			var payload struct {
				Decision extensioneagain.Decision `json:"extension_eagain_timed"`
			}
			require.NoError(t, json.Unmarshal(committed.Payload, &payload))
			require.EqualValues(t, 1, payload.Decision.Count)
			reopen := func() {
				require.NoError(t, runtime.Close(ctx))
				runtime, err = sqlite.NewFromConfig(ctx, config)
				require.NoError(t, err)
			}
			reopen()
			if mode != "expired" {
				require.Equal(t, jobdb.JobStatusAwaitingFuture, info.Status)
				lease, err := runtime.GetJobLease(ctx, jobdb.GetJobLeaseRequest{JobKey: key, Routes: []jobdb.Route{{JobType: "recipe"}}, WorkerID: "early", LeaseDuration: time.Minute})
				require.NoError(t, err)
				require.Nil(t, lease)
				if mode != "cancel_parked" {
					waitForCompilerJobReady(t, runtime, key, 1, time.Sleep)
				}
			}
			require.NoFileExists(t, dependentLog)
			if mode == "cancel_parked" || mode == "cancel_queued" {
				require.NoError(t, runtime.CancelJob(ctx, jobdb.CancelJobRequest{JobKey: key, Reason: "cancel timed retry"}))
				reopen()
				info, err := runtime.GetJob(ctx, key)
				require.NoError(t, err)
				require.Equal(t, jobdb.JobStatusCancelled, info.Status)
				launches, err := os.ReadFile(log)
				require.NoError(t, err)
				require.Len(t, strings.Fields(string(launches)), 1)
				require.NoFileExists(t, dependentLog)
				return
			}
			if mode == "queued_expired" {
				require.False(t, payload.Decision.EligibleAt.IsZero())
				require.True(t, payload.Decision.EligibleAt.Before(payload.Decision.RetryBefore))
				time.Sleep(time.Until(payload.Decision.RetryBefore))
			}
			out, err = runNegotiatingRecipe(t, runtime, key, allocation, true)
			require.NoError(t, err)
			launches, err := os.ReadFile(log)
			require.NoError(t, err)
			paths := strings.Fields(string(launches))
			if mode == "expired" || mode == "queued_expired" {
				require.Len(t, paths, 1)
				require.ErrorContains(t, out.JobError, extensioneagain.ExpiredMessage)
				reopen()
				chapters, err := runtime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: key})
				require.NoError(t, err)
				found := 0
				var retained bool
				for _, chapter := range chapters {
					if chapter.Ordinal == checkpoint.Ordinal {
						retained = true
						require.NotEmpty(t, checkpoint.Artifacts)
						require.Equal(t, checkpoint.Artifacts, chapter.Artifacts)
					}
					body, ok := chapter.Body.(jobdb.ExecutionChapter)
					if !ok {
						continue
					}
					record, err := jobdb.DecodeExecutionRecord(body.Record)
					require.NoError(t, err)
					var app jobdb.AppErrorPayload
					if record.Kind == "result" && record.ID == committed.ID {
						found++
						require.NoError(t, json.Unmarshal(record.Error, &app))
						require.Equal(t, extensioneagain.ExpiredMessage, app.Message)
						require.Equal(t, "provider_retry_exhausted", app.Attrs["code"])
						require.Equal(t, "retry_admission", app.Attrs["stage"])
						require.EqualValues(t, payload.Decision.Count, app.Attrs["retry_count"])
						require.Equal(t, payload.Decision.RetryBefore.Format(time.RFC3339Nano), app.Attrs["retry_before"])
					}
				}
				require.Equal(t, 1, found)
				require.True(t, retained)
				require.NoFileExists(t, dependentLog)
				return
			}
			require.NoError(t, out.JobError)
			require.Len(t, paths, 2)
			require.NotEqual(t, paths[0], paths[1])
			require.FileExists(t, dependentLog)
			require.Equal(t, map[string]any{"done": true}, gitLifecycleOutput(t, out)["result"])
		})
	}
}
