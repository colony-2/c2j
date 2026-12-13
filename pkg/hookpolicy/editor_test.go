package hookpolicy

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/colony-2/c2j/pkg/jobconfig"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

type fixtureAdmin struct {
	jobdb.ConfigurationAdmin
	jobdb.CellConfigurationAdmin
	test         *testing.T
	tenant, cell PolicySnapshot
	nextRevision string
	writes       []string
}

func (admin *fixtureAdmin) write(target *PolicySnapshot, write, expected string, value json.RawMessage) (string, error) {
	admin.writes = append(admin.writes, write)
	if expected != target.Revision {
		return "", jobdb.ErrConfigurationRevisionMismatch
	}
	target.Revision, target.Value = admin.nextRevision, value
	return target.Revision, nil
}

func (admin *fixtureAdmin) SetTenantConfigurationValue(_ context.Context, request jobdb.SetTenantConfigurationValueRequest) (string, error) {
	require.Equal(admin.test, admin.tenant.TenantID, request.TenantID)
	require.Equal(admin.test, TenantKey, request.Name)
	require.NotNil(admin.test, request.ExpectedRevision)
	return admin.write(&admin.tenant, "tenant-set", *request.ExpectedRevision, request.Value)
}

func (admin *fixtureAdmin) SetCellConfigurationValue(_ context.Context, request jobdb.SetCellConfigurationValueRequest) (string, error) {
	require.Equal(admin.test, jobdb.CellKey{TenantID: admin.cell.TenantID, CellID: admin.cell.CellID}, request.CellKey)
	require.Equal(admin.test, CellLocalKey, request.Name)
	return admin.write(&admin.cell, "cell-set", request.ExpectedRevision, request.Value)
}

func (admin *fixtureAdmin) RemoveCellConfigurationValue(_ context.Context, request jobdb.RemoveCellConfigurationValueRequest) (string, error) {
	require.Equal(admin.test, jobdb.CellKey{TenantID: admin.cell.TenantID, CellID: admin.cell.CellID}, request.CellKey)
	require.Equal(admin.test, CellLocalKey, request.Name)
	return admin.write(&admin.cell, "cell-remove", request.ExpectedRevision, nil)
}

func TestEditorPortableFixtures(t *testing.T) {
	var data struct {
		Version int
		Hook    string
		Cases   []struct {
			Name, Scope, Source string
			Entry               Entry
			View                PolicyView
			Edit                *PolicyEdit
			CurrentTenant       *PolicySnapshot `json:"current_tenant"`
			CurrentCell         *PolicySnapshot `json:"current_cell"`
			OtherCell           *PolicySnapshot `json:"other_cell"`
			OtherSource         string          `json:"other_source"`
			ExpectedWrite       string          `json:"expected_write"`
			ExpectedValue       json.RawMessage `json:"expected_value"`
			NextRevision        string          `json:"next_revision"`
			EditError           string          `json:"edit_error"`
			ViewError           string          `json:"view_error"`
		}
	}
	raw, err := os.ReadFile("testdata/editor-v1.json")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &data))
	require.Equal(t, 1, data.Version)
	for _, fixture := range data.Cases {
		t.Run(fixture.Name, func(t *testing.T) {
			admin := &fixtureAdmin{test: t, tenant: fixture.View.Tenant, cell: *fixture.View.Cell, nextRevision: fixture.NextRevision}
			if fixture.CurrentTenant != nil {
				admin.tenant = *fixture.CurrentTenant
			}
			if fixture.CurrentCell != nil {
				admin.cell = *fixture.CurrentCell
			}
			beforeTenant, beforeCell := admin.tenant, admin.cell
			if fixture.Edit != nil {
				from := fixture.View.Tenant
				if fixture.Scope == "cell" {
					from = *fixture.View.Cell
				}
				editor := Editor{TenantAdmin: admin, CellAdmin: admin}
				saved, err := editor.Apply(t.Context(), from, *fixture.Edit)
				if fixture.ExpectedWrite == "" {
					require.Empty(t, admin.writes)
				} else {
					require.Equal(t, []string{fixture.ExpectedWrite}, admin.writes)
				}
				switch fixture.EditError {
				case "":
					require.NoError(t, err)
					require.Equal(t, from.TenantID, saved.TenantID)
					require.Equal(t, from.CellID, saved.CellID)
					require.Equal(t, fixture.NextRevision, saved.Revision)
					if fixture.ExpectedValue == nil {
						require.Nil(t, saved.Value)
					} else {
						require.JSONEq(t, string(fixture.ExpectedValue), string(saved.Value))
					}
				case "conflict":
					require.ErrorIs(t, err, jobdb.ErrConfigurationRevisionMismatch)
				case "local-entry-required":
					require.ErrorIs(t, err, ErrLocalEntryRequired)
				default:
					require.ErrorContains(t, err, fixture.EditError)
				}
				if err != nil || fixture.Scope != "tenant" {
					require.Equal(t, beforeTenant, admin.tenant)
				}
				if err != nil || fixture.Scope != "cell" {
					require.Equal(t, beforeCell, admin.cell)
				}
			}
			actual, err := (PolicyView{Tenant: admin.tenant, Cell: &admin.cell}).Entries(data.Hook)
			if fixture.ViewError != "" {
				require.ErrorContains(t, err, fixture.ViewError)
				require.Nil(t, actual)
			} else if fixture.Source != "" {
				require.NoError(t, err)
				require.Equal(t, EffectiveEntry{Effective: fixture.Entry, Source: fixture.Source}, actual[data.Hook])
			}
			if fixture.OtherCell != nil {
				other, err := (PolicyView{Tenant: admin.tenant, Cell: fixture.OtherCell}).Entries(data.Hook)
				require.NoError(t, err)
				require.Equal(t, EffectiveEntry{Effective: Empty(), Source: fixture.OtherSource}, other[data.Hook])
			}
		})
	}
}

func TestEditorRejectsInvalidDeltasAndCompleteGrants(t *testing.T) {
	const hook = "check.yaml"
	from := PolicySnapshot{TenantID: "tenant", CellID: "cell", Revision: "C1", Value: json.RawMessage(`{"version":1,"hooks":{"check.yaml":{"perms":{"jobdb":{}}}}}`)}
	admin := &fixtureAdmin{test: t, cell: from}
	editor := Editor{CellAdmin: admin}
	for _, edit := range []PolicyEdit{
		{Hook: hook, Operation: "remove", Secrets: []string{"*"}},
		{Hook: hook, Operation: "add", Secrets: []string{"TEST"}, Trust: Trust{Mode: "commit", Commit: "abcdef"}},
		{Hook: hook, Operation: "set", Entry: &Entry{Perms: permissions.Spec{JobDB: &permissions.JobDB{Jobs: permissions.JobPermissions{Submit: true, CellNames: []string{}}}}, Trust: SourceTrust{Submit: &Trust{Mode: "candidate"}}}},
	} {
		_, err := editor.Apply(t.Context(), from, edit)
		require.Error(t, err)
	}
	from.Revision = ""
	_, err := editor.Apply(t.Context(), from, PolicyEdit{Hook: hook, Operation: "clear"})
	require.ErrorIs(t, err, jobdb.ErrConfigurationConditionRequired)
	require.Empty(t, admin.writes)
}

func TestEditorPolicyKeysAreReservedFromJobConfig(t *testing.T) {
	for _, key := range []string{CellLocalKey, TenantKey, CellKey("example.test/service")} {
		require.ErrorContains(t, (jobconfig.Values{key: json.RawMessage(`null`)}).Validate(), "reserved")
	}
}
