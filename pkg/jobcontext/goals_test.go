package jobcontext

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExactJobContextMerge(t *testing.T) {
	a := StartedJobContext{TenantID: "t", JobID: "a", Cell: "app", CellID: "cell", CellRepo: "example.test/app"}
	b := a
	b.JobID = "b"
	out, err := MergeStartedJobs(StartedJobsContext{Items: []StartedJobContext{a, b}}, StartedJobsContext{Items: []StartedJobContext{a}})
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, out.JobIDs)
	for _, change := range []func(*StartedJobContext){func(v *StartedJobContext) { v.Cell = "other" }, func(v *StartedJobContext) { v.CellID = "other" }, func(v *StartedJobContext) { v.CellRepo = "example.test/other" }} {
		conflict := a
		change(&conflict)
		_, err = MergeStartedJobs(out, StartedJobsContext{Items: []StartedJobContext{conflict}})
		require.ErrorContains(t, err, "conflicting captured")
	}
	incomplete := a
	incomplete.JobID = ""
	_, err = MergeStartedJobs(StartedJobsContext{Items: []StartedJobContext{incomplete}})
	require.Error(t, err)
	raw, err := json.Marshal(EmptyStartedJobsContext())
	require.NoError(t, err)
	require.JSONEq(t, `{"items":[],"job_ids":[]}`, string(raw))
	var historical StartedJobsContext
	require.NoError(t, json.Unmarshal([]byte(`{"items":[{"tenant_id":"t","job_id":"a","goal_id":"G"}],"goal_ids":["G"]}`), &historical))
	require.ErrorContains(t, json.Unmarshal([]byte(`{"items":[],"unknown":true}`), &historical), "unknown field")
	require.Equal(t, "a", historical.Items[0].JobID)
	raw, err = json.Marshal(historical)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "goal_id")
}

func TestExactJobContextEnvironment(t *testing.T) {
	env := EnvForCurrent(Current{TenantID: "tenant", JobID: "child"})
	env = MergeProtectedEnv(map[string]string{legacyCurrentGoalEnv: "forged"}, env)
	current, present, err := CurrentFromEnv(func(k string) string { return env[k] })
	require.NoError(t, err)
	require.True(t, present)
	require.Empty(t, env[legacyCurrentGoalEnv])
	require.Equal(t, "child", ParentFromCurrent(current).JobID)
	delete(env, legacyCurrentGoalEnv)
	_, _, err = CurrentFromEnv(func(k string) string { return env[k] })
	require.NoError(t, err)
	_, present, err = CurrentFromEnv(func(key string) string {
		if key == legacyCurrentGoalEnv {
			return "saved"
		}
		return ""
	})
	require.True(t, present)
	require.Error(t, err)
}
