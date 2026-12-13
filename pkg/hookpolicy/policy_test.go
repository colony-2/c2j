package hookpolicy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestPolicyInheritanceAndEdits(t *testing.T) {
	hook := ".c2/hooks/check.yaml"
	repo := "https://example.com/service"
	s := Snapshot{Repository: repo}
	d, err := Edit(s, false, hook, "add", []string{"A", "B"}, true, Trust{Mode: "candidate"}, false, nil)
	require.NoError(t, err)
	s.Tenant = &d
	_, err = Edit(s, true, hook, "remove", []string{"A"}, false, Trust{}, false, nil)
	require.ErrorIs(t, err, ErrLocalEntryRequired)
	override := Entry{Perms: permissions.Spec{JobDB: &permissions.JobDB{}}, Trust: SourceTrust{Secrets: map[string]Trust{"B": {Mode: "candidate"}}, Submit: &Trust{Mode: "candidate"}}}
	override.Perms.JobDB.Secrets.Resolve = []string{"B"}
	override.Perms.JobDB.Jobs.Submit = true
	c, err := Edit(s, true, hook, "set", nil, false, Trust{}, false, &override)
	require.NoError(t, err)
	s.Cell = &c
	e, source := s.Select(hook)
	require.Equal(t, "cell", source)
	require.Equal(t, []string{"B"}, e.Perms.JobDB.Secrets.Resolve)
	require.True(t, e.Perms.JobDB.Jobs.Submit)
	d, err = Edit(s, false, hook, "add", []string{"C"}, false, Trust{Mode: "candidate"}, false, nil)
	require.NoError(t, err)
	s.Tenant = &d
	e, _ = s.Select(hook)
	require.Equal(t, []string{"B"}, e.Perms.JobDB.Secrets.Resolve)
	c, err = Edit(s, true, hook, "remove", []string{"B"}, true, Trust{}, false, nil)
	require.NoError(t, err)
	s.Cell = &c
	e, source = s.Select(hook)
	require.Equal(t, "cell", source)
	require.Empty(t, e.Perms.JobDB.Secrets.Resolve)
	require.False(t, e.Perms.JobDB.Jobs.Submit)
	c, err = Edit(s, true, hook, "inherit", nil, false, Trust{}, false, nil)
	require.NoError(t, err)
	s.Cell = &c
	e, source = s.Select(hook)
	require.Equal(t, "tenant", source)
	require.Len(t, e.Perms.JobDB.Secrets.Resolve, 3)
	e, source = s.Select("other.yaml")
	require.Equal(t, "none", source)
	require.Empty(t, e.Perms.JobDB.Secrets.Resolve)
	require.False(t, e.Perms.JobDB.Jobs.Submit)
	_, err = Edit(s, true, hook, "add", []string{"A"}, false, Trust{Mode: "commit", Commit: strings.Repeat("a", 40)}, false, nil)
	require.ErrorIs(t, err, ErrLocalEntryRequired)
}

func TestPolicyValidationAndAuthority(t *testing.T) {
	for _, raw := range []string{`{"perms":{"jobdb":{"jobs":{"submit":null}}}}`, `{"perms":{"jobdb":{"config":{"read":true}}}}`, `{"perms":{},"perms":{}}`, `{"perms":{"jobdb":{"secrets":{"resolve":["A"]}}}}`, `{"perms":{"jobdb":{"jobs":{"submit":true}}}}`} {
		var e Entry
		err := Decode([]byte(raw), &e)
		if err == nil {
			err = e.Validate()
		}
		require.Error(t, err, raw)
	}
	d, err := Edit(Snapshot{}, false, "hook.yaml", "add", []string{"A"}, true, Trust{Mode: "commit", Commit: strings.Repeat("a", 40)}, false, nil)
	require.NoError(t, err)
	e := d.Hooks["hook.yaml"]
	_, err = e.Authority(strings.Repeat("b", 40), permissions.State{}, nil)
	require.ErrorContains(t, err, "not authorized")
	a, err := e.Authority(strings.Repeat("a", 40), permissions.State{}, nil)
	require.NoError(t, err)
	require.NoError(t, a.CheckInput("A"))
	require.Error(t, a.CheckInput("B"))
	require.True(t, a.Grant.Jobs.Submit)
	a, err = e.Authority(strings.Repeat("a", 40), permissions.State{Limit: &permissions.JobDB{}}, nil)
	require.NoError(t, err)
	require.Error(t, a.CheckInput("A"))
	require.False(t, a.Grant.Jobs.Submit)
	a, err = Empty().Authority(strings.Repeat("a", 40), permissions.State{}, nil)
	require.NoError(t, err)
	g, err := a.Resolve([]string{"git-credential"})
	require.NoError(t, err)
	require.Empty(t, g.Secrets.Resolve)
	require.False(t, g.Jobs.Submit)
}

func TestPolicyDecodeRequiresCanonicalFields(t *testing.T) {
	const canonical = `{"perms":{"jobdb":{"jobs":{"submit":true}}},"source_trust":{"jobdb.jobs.submit":{"mode":"commit","commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}`
	for _, test := range []struct {
		name, canonical, invalid string
	}{
		{"entry field", `"source_trust"`, `"Source_Trust"`},
		{"capability field", `"jobdb.jobs.submit"`, `"JOBDB.JOBS.SUBMIT"`},
		{"trust mode", `"mode"`, `"Mode"`},
		{"commit field", `"commit":`, `"Commit":`},
		{"ambiguous mode", `"mode":"commit"`, `"mode":"commit","Mode":"commit"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var entry Entry
			require.ErrorContains(t, Decode([]byte(strings.Replace(canonical, test.canonical, test.invalid, 1)), &entry), "unknown field")
		})
	}
	var entry Entry
	require.NoError(t, Decode([]byte(strings.Replace(canonical, `"mode"`, `"m\u006fde"`, 1)), &entry))
	require.NoError(t, entry.Validate())
	require.Equal(t, &Trust{Mode: "commit", Commit: strings.Repeat("a", 40)}, entry.Trust.Submit)
	require.ErrorContains(t, Decode([]byte(strings.Replace(canonical, `"mode":"commit"`, `"mode":"commit","m\u006fde":"commit"`, 1)), &entry), "duplicate")
}

func TestCellCreationRequiresSourceTrustAndRespectsChildCeiling(t *testing.T) {
	entry := Entry{Perms: permissions.Spec{JobDB: &permissions.JobDB{Cells: permissions.CellPermissions{Create: true, CellNames: []string{"reports"}}}}}
	require.ErrorContains(t, entry.Validate(), "source_trust")
	entry.Trust.CreateCells = &Trust{Mode: "commit", Commit: strings.Repeat("a", 40)}
	require.NoError(t, entry.Validate())
	_, err := entry.Authority(strings.Repeat("b", 40), permissions.State{}, nil)
	require.ErrorContains(t, err, "not authorized")
	state, err := entry.Authority(strings.Repeat("a", 40), permissions.State{}, nil)
	require.NoError(t, err)
	require.True(t, state.Grant.Cells.Create)
	require.False(t, state.ChildGrant.Cells.Create)
	entry.Trust.CreateCells = &Trust{Mode: "candidate"}
	state, err = entry.Authority(strings.Repeat("b", 40), permissions.State{}, nil)
	require.NoError(t, err)
	require.Equal(t, entry.Perms.JobDB.Cells, state.ChildGrant.Cells)
	state, err = entry.Authority(strings.Repeat("b", 40), permissions.State{Limit: &permissions.JobDB{}}, nil)
	require.NoError(t, err)
	require.False(t, state.Grant.Cells.Create)
}

func TestCaptureRejectsBrokenBindingsAndCopies(t *testing.T) {
	repo := "https://example.com/repo"
	d := Document{Version: 1, Repository: repo, Hooks: map[string]Entry{"hook.yaml": Empty()}}
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	s, err := Capture(jobdb.ConfigurationSnapshot{Revision: "1", Values: map[string]json.RawMessage{CellKey(repo): raw}}, repo)
	require.NoError(t, err)
	e, _ := s.Select("hook.yaml")
	e.Perms.JobDB.Jobs.Submit = true
	e, _ = s.Select("hook.yaml")
	require.False(t, e.Perms.JobDB.Jobs.Submit)
	_, err = Capture(jobdb.ConfigurationSnapshot{Values: map[string]json.RawMessage{CellKey("https://other/repo"): raw}}, "https://other/repo")
	require.Error(t, err)
	_, err = Capture(jobdb.ConfigurationSnapshot{Values: map[string]json.RawMessage{TenantKey: []byte(`null`)}}, repo)
	require.Error(t, err)
}

func TestHookInheritedOverridesRespectAdministrativeCeiling(t *testing.T) {
	disabled, enabled := false, true
	grant := permissions.JobDB{Jobs: permissions.JobPermissions{Submit: true}}
	entry := Entry{Perms: permissions.Spec{JobDB: &grant}, Trust: SourceTrust{Submit: &Trust{Mode: "candidate"}}}
	call := &permissions.Spec{Inherit: true, Overrides: &permissions.JobDBOverrides{Jobs: permissions.JobOverrides{Submit: &disabled}}}
	s, err := entry.Authority(strings.Repeat("a", 40), permissions.State{}, call)
	require.NoError(t, err)
	g, err := s.Resolve(nil)
	require.NoError(t, err)
	require.False(t, g.Jobs.Submit)
	require.True(t, s.Limit.Jobs.Submit)
	replacement, err := s.Enter(&permissions.Spec{Inherit: true, Overrides: &permissions.JobDBOverrides{Jobs: permissions.JobOverrides{Submit: &enabled}}}, false)
	require.NoError(t, err)
	g, err = replacement.Resolve(nil)
	require.NoError(t, err)
	require.True(t, g.Jobs.Submit)
	call.Overrides.Jobs.Submit = &enabled
	_, err = Empty().Authority(strings.Repeat("a", 40), permissions.State{}, call)
	require.ErrorContains(t, err, "exceed")
	entry.Perms = *call
	require.ErrorContains(t, entry.Validate(), "administrative hook policy requires a complete grant")
}
