package cellsecret_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/colony-2/c2j/internal/cellsecrettest"
	"github.com/colony-2/c2j/pkg/cellsecret"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/stretchr/testify/require"
)

func remoteClient(t *testing.T, server *httptest.Server, token string) cellsecret.Client {
	t.Helper()
	httpClient := *server.Client()
	httpClient.Transport = fixtureToken{token, httpClient.Transport}
	runtime, err := remote.New(server.URL, &httpClient)
	require.NoError(t, err)
	return cellsecret.New(runtime)
}

type fixtureToken struct {
	token string
	next  http.RoundTripper
}

func (auth fixtureToken) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+auth.token)
	return auth.next.RoundTrip(request)
}

func TestCellSecretCRUDIsolationAndConditions(t *testing.T) {
	fixture := cellsecrettest.New(t)
	server, calls := fixture.Serve(t, 0)
	ctx := t.Context()
	project, id, name := cellsecrettest.Project, fixture.Target.ID, cellsecrettest.Name
	client := remoteClient(t, server, "both")
	items, err := client.List(ctx, project, id)
	require.NoError(t, err)
	require.Empty(t, items, "project default is not an explicit override")
	_, err = client.List(ctx, project, fixture.Other.ID)
	require.ErrorIs(t, err, jobdb.ErrCellNotFound)
	_, err = client.Set(ctx, project, fixture.Other.ID, name, cellsecrettest.Canary, cellsecret.SetOptions{})
	require.ErrorIs(t, err, jobdb.ErrCellNotFound)
	require.ErrorIs(t, client.Remove(ctx, project, fixture.Other.ID, name, cellsecret.RemoveOptions{}), jobdb.ErrCellNotFound)

	first, err := client.Set(ctx, project, id, name, cellsecrettest.Canary, cellsecret.SetOptions{IfAbsent: true})
	require.NoError(t, err)
	require.NotEmpty(t, first.Revision)
	wire, err := json.Marshal(first)
	require.NoError(t, err)
	want, err := json.Marshal(map[string]string{"projectId": project, "cellId": id, "name": name, "revision": first.Revision})
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(wire))
	_, err = client.Set(ctx, project, id, name, "duplicate", cellsecret.SetOptions{IfAbsent: true})
	require.ErrorIs(t, err, jobdb.ErrCellSecretPreconditionFailed)
	_, err = client.Set(ctx, project, id, name, "conflicting", cellsecret.SetOptions{IfAbsent: true, ExpectedRevision: first.Revision})
	require.ErrorIs(t, err, jobdb.ErrInvalidSecretRequest)
	fixture.AssertValue(t, project, fixture.Target, cellsecrettest.Canary)

	const updated = " \t" + cellsecrettest.Canary + " ☃\n"
	second, err := client.Set(ctx, project, id, name, updated, cellsecret.SetOptions{ExpectedRevision: first.Revision})
	require.NoError(t, err)
	require.NotEqual(t, first.Revision, second.Revision)
	_, err = client.Set(ctx, project, id, name, "stale", cellsecret.SetOptions{ExpectedRevision: first.Revision})
	require.ErrorIs(t, err, jobdb.ErrCellSecretPreconditionFailed)
	require.ErrorIs(t, client.Remove(ctx, project, id, name, cellsecret.RemoveOptions{ExpectedRevision: first.Revision}), jobdb.ErrCellSecretPreconditionFailed)
	items, err = client.List(ctx, project, id)
	require.NoError(t, err)
	require.Equal(t, []jobdb.CellSecretOverride{second}, items)
	fixture.AssertValue(t, project, fixture.Target, updated)
	require.NoError(t, client.Remove(ctx, project, id, name, cellsecret.RemoveOptions{ExpectedRevision: second.Revision}))
	items, err = client.List(ctx, project, id)
	require.NoError(t, err)
	require.Empty(t, items)
	fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)

	_, err = client.Set(ctx, project, id, name, "before unconditional update", cellsecret.SetOptions{})
	require.NoError(t, err)
	_, err = client.Set(ctx, project, id, name, "", cellsecret.SetOptions{})
	require.NoError(t, err)
	fixture.AssertValue(t, project, fixture.Target, "")
	require.NoError(t, client.Remove(ctx, project, id, name, cellsecret.RemoveOptions{}))
	fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)
	fixture.AssertIsolated(t)
	require.Zero(t, calls.LegacyWrites.Load())
}

func TestCellSecretAuthorizationAndFailure(t *testing.T) {
	fixture := cellsecrettest.New(t)
	project, id, name := cellsecrettest.Project, fixture.Target.ID, cellsecrettest.Name
	for _, scenario := range []struct {
		name, token string
		status      int
		list, edit  error
	}{
		{"inventory-only", "inventory", 0, nil, jobdb.ErrCellSecretAdminDenied},
		{"edit-only", "edit", 0, jobdb.ErrCellSecretAdminDenied, nil},
		{"unverified", "unknown", 0, jobdb.ErrCellSecretAdminDenied, jobdb.ErrCellSecretAdminDenied},
		{"wrong-project", "other-project", 0, jobdb.ErrCellSecretAdminDenied, jobdb.ErrCellSecretAdminDenied},
		{"unsupported", "both", 501, jobdb.ErrCellSecretAdminUnsupported, jobdb.ErrCellSecretAdminUnsupported},
		{"missing-route", "both", 404, jobdb.ErrCellNotFound, jobdb.ErrCellNotFound},
		{"unavailable", "both", 503, jobdb.ErrSecretsUnavailable, jobdb.ErrSecretsUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server, calls := fixture.Serve(t, scenario.status)
			client := remoteClient(t, server, scenario.token)
			ctx := t.Context()
			before, err := fixture.DB.SetCellSecretOverride(cellsecrettest.Grant(ctx, project, jobdb.CellSecretEdit), jobdb.SetCellSecretOverrideRequest{
				CellKey: cellsecrettest.Key(project, fixture.Target), Name: name, Value: "original",
			})
			require.NoError(t, err)
			_, err = client.List(ctx, project, id)
			checkCellSecretError(t, err, scenario.list)
			_, err = client.Set(ctx, project, id, name, cellsecrettest.Canary, cellsecret.SetOptions{})
			checkCellSecretError(t, err, scenario.edit)
			if scenario.edit == nil {
				fixture.AssertValue(t, project, fixture.Target, cellsecrettest.Canary)
			}
			checkCellSecretError(t, client.Remove(ctx, project, id, name, cellsecret.RemoveOptions{}), scenario.edit)
			items, err := fixture.DB.ListCellSecretOverrides(cellsecrettest.Grant(ctx, project, jobdb.CellSecretInventory), cellsecrettest.Key(project, fixture.Target))
			require.NoError(t, err)
			if scenario.edit != nil {
				require.Equal(t, []jobdb.CellSecretOverride{before}, items)
				fixture.AssertValue(t, project, fixture.Target, "original")
				require.NoError(t, fixture.DB.RemoveCellSecretOverride(cellsecrettest.Grant(ctx, project, jobdb.CellSecretEdit), jobdb.RemoveCellSecretOverrideRequest{CellKey: cellsecrettest.Key(project, fixture.Target), Name: name}))
			} else {
				require.Empty(t, items)
			}
			fixture.AssertValue(t, project, fixture.Target, cellsecrettest.ProjectValue)
			fixture.AssertIsolated(t)
			require.EqualValues(t, 3, calls.Protected.Load())
			require.Zero(t, calls.LegacyWrites.Load())
		})
	}
}

func checkCellSecretError(t *testing.T, err, want error) {
	t.Helper()
	if want == nil {
		require.NoError(t, err)
		return
	}
	require.ErrorIs(t, err, want)
	require.NotContains(t, err.Error(), cellsecrettest.Canary)
}

func TestCellSecretTrustedContextAndExplicitIDs(t *testing.T) {
	fixture := cellsecrettest.New(t)
	client := cellsecret.New(fixture.DB)
	project, id, name := cellsecrettest.Project, fixture.Target.ID, cellsecrettest.Name
	ctx := t.Context()
	_, err := cellsecret.New(nil).List(ctx, project, id)
	require.ErrorIs(t, err, jobdb.ErrCellSecretAdminUnsupported)
	_, err = client.List(ctx, "", id)
	require.ErrorIs(t, err, jobdb.ErrInvalidSecretRequest)
	_, err = client.Set(ctx, project, "", name, cellsecrettest.Canary, cellsecret.SetOptions{})
	require.ErrorIs(t, err, jobdb.ErrInvalidSecretRequest)
	require.ErrorIs(t, client.Remove(ctx, project, "", name, cellsecret.RemoveOptions{}), jobdb.ErrInvalidSecretRequest)
	edit := cellsecrettest.Grant(ctx, project, jobdb.CellSecretEdit)
	inventory := cellsecrettest.Grant(ctx, project, jobdb.CellSecretInventory)
	_, err = client.Set(ctx, project, id, name, cellsecrettest.Canary, cellsecret.SetOptions{})
	require.ErrorIs(t, err, jobdb.ErrCellSecretAdminDenied)
	item, err := client.Set(edit, project, id, name, cellsecrettest.Canary, cellsecret.SetOptions{})
	require.NoError(t, err)
	_, err = client.List(ctx, project, id)
	require.ErrorIs(t, err, jobdb.ErrCellSecretAdminDenied)
	items, err := client.List(inventory, project, id)
	require.NoError(t, err)
	require.Equal(t, []jobdb.CellSecretOverride{item}, items)
	require.ErrorIs(t, client.Remove(ctx, project, id, name, cellsecret.RemoveOptions{}), jobdb.ErrCellSecretAdminDenied)
	require.NoError(t, client.Remove(edit, project, id, name, cellsecret.RemoveOptions{}))
}
