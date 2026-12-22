package cellsecrettest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/stretchr/testify/require"
)

const (
	Project      = "commerce"
	OtherProject = "other"
	Name         = "signing/key"
	Canary       = "CELL-VALUE-CANARY"
	ProjectValue = "PROJECT-VALUE-CANARY"
	OtherDefault = "OTHER-DEFAULT-CANARY"
	SiblingValue = "SIBLING-VALUE-CANARY"
	OtherValue   = "OTHER-CELL-VALUE-CANARY"
)

type Fixture struct {
	DB                              *sqlite.Runtime
	Target, Sibling, Other, Retired jobdb.Cell
	OtherDefaultCell                jobdb.Cell
	SiblingMetadata, OtherMetadata  jobdb.CellSecretOverride
}

func New(t *testing.T) *Fixture {
	t.Helper()
	ctx := celltest.Context(t.Context())
	db, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: celltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(context.Background())) })
	create := func(project, name string) jobdb.Cell {
		cell, err := db.CreateCell(ctx, jobdb.CreateCellRequest{TenantID: project, Name: name, Repo: "example.test/" + name})
		require.NoError(t, err)
		return cell
	}
	original := create(Project, "payments")
	newName := "billing"
	target, err := db.UpdateCell(ctx, jobdb.UpdateCellRequest{CellKey: Key(Project, original), IfMatch: strconv.Quote(original.Revision), Name: &newName})
	require.NoError(t, err)
	require.Equal(t, original.ID, target.ID)
	retired := create(Project, "retired")
	retired, err = db.RetireCell(ctx, jobdb.RetireCellRequest{CellKey: Key(Project, retired), IfMatch: strconv.Quote(retired.Revision)})
	require.NoError(t, err)
	fixture := &Fixture{DB: db, Target: target, Sibling: create(Project, "sibling"), Other: create(OtherProject, "billing"), Retired: retired}
	fixture.OtherDefaultCell = create(OtherProject, "project-default")
	require.NoError(t, db.SetDevSecret(ctx, Project, Name, ProjectValue))
	require.NoError(t, db.SetDevSecret(ctx, OtherProject, Name, OtherDefault))
	seed := func(project string, cell jobdb.Cell, value string) jobdb.CellSecretOverride {
		item, err := db.SetCellSecretOverride(Grant(ctx, project, jobdb.CellSecretEdit), jobdb.SetCellSecretOverrideRequest{CellKey: Key(project, cell), Name: Name, Value: value})
		require.NoError(t, err)
		return item
	}
	fixture.SiblingMetadata = seed(Project, fixture.Sibling, SiblingValue)
	fixture.OtherMetadata = seed(OtherProject, fixture.Other, OtherValue)
	return fixture
}

func Key(project string, cell jobdb.Cell) jobdb.CellKey {
	return jobdb.CellKey{TenantID: project, CellID: cell.ID}
}

func Grant(ctx context.Context, project string, op jobdb.CellSecretAdminOperation) context.Context {
	ctx = jobdb.WithCellSecretAdminCaller(ctx, "verified-fixture")
	return jobdb.WithCellSecretAdministration(ctx, "verified-fixture", project, op)
}

func (fixture *Fixture) AssertValue(t *testing.T, project string, cell jobdb.Cell, want string) {
	t.Helper()
	ctx := celltest.Context(t.Context())
	job, err := fixture.DB.SubmitJob(ctx, jobdb.SubmitJobRequest{Job: jobdb.SubmitJob{
		TenantId: project, Cell: cell.Name, CellRepo: cell.Repo, JobType: "fixture", Data: jobdb.NewTaskDataOrPanic(1),
	}})
	require.NoError(t, err)
	lease, err := fixture.DB.GetJobLease(ctx, jobdb.GetJobLeaseRequest{
		JobKey: job.JobKey, WorkerID: "fixture", Routes: []jobdb.Route{{JobType: "fixture"}}, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.NotNil(t, lease)
	result, err := lease.ResolveSecrets(ctx, []string{Name})
	require.NoError(t, err)
	require.Contains(t, result.Secrets, Name)
	require.Equal(t, want, result.Secrets[Name].Value)
}

func (fixture *Fixture) AssertIsolated(t *testing.T) {
	t.Helper()
	for _, entry := range []struct {
		project string
		cell    jobdb.Cell
		item    jobdb.CellSecretOverride
		value   string
	}{
		{Project, fixture.Sibling, fixture.SiblingMetadata, SiblingValue},
		{OtherProject, fixture.Other, fixture.OtherMetadata, OtherValue},
	} {
		items, err := fixture.DB.ListCellSecretOverrides(Grant(t.Context(), entry.project, jobdb.CellSecretInventory), Key(entry.project, entry.cell))
		require.NoError(t, err)
		require.Equal(t, []jobdb.CellSecretOverride{entry.item}, items)
		fixture.AssertValue(t, entry.project, entry.cell, entry.value)
	}
	fixture.AssertValue(t, OtherProject, fixture.OtherDefaultCell, OtherDefault)
}

type Requests struct {
	Protected, LegacyWrites, TenantLists, Redirected atomic.Int32
}

func (fixture *Fixture) Serve(t *testing.T, status int) (*httptest.Server, *Requests) {
	t.Helper()
	var backend jobdb.ConsumerRuntime = fixture.DB
	if status == http.StatusNotImplemented {
		backend = struct {
			jobdb.ConsumerRuntime
			jobdb.ConfigurationAdmin
		}{fixture.DB, fixture.DB}
	}
	handler := remote.NewConsumerServer(backend)
	calls := &Requests{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/redirected" {
			calls.Redirected.Add(1)
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		if strings.HasPrefix(request.URL.Path, "/dev/") {
			if request.Method != http.MethodGet {
				calls.LegacyWrites.Add(1)
				writer.WriteHeader(http.StatusNoContent)
				return
			}
			calls.TenantLists.Add(1)
		}
		token := strings.TrimPrefix(request.Header.Get("Authorization"), "Bearer ")
		ctx := request.Context()
		if token != "registry-denied" {
			ctx = celltest.Context(ctx)
		}
		if strings.Contains(request.URL.Path, "/secret-overrides") {
			calls.Protected.Add(1)
			switch status {
			case http.StatusTemporaryRedirect:
				http.Redirect(writer, request, "/redirected", status)
				return
			case http.StatusNotFound, http.StatusServiceUnavailable:
				http.Error(writer, Canary, status)
				return
			}
			if token == "both" || token == "inventory" || token == "edit" || token == "other-project" {
				project := Project
				if token == "other-project" {
					project = OtherProject
				}
				if request.Method == http.MethodGet && token != "edit" {
					ctx = Grant(ctx, project, jobdb.CellSecretInventory)
				} else if request.Method != http.MethodGet && token != "inventory" {
					ctx = Grant(ctx, project, jobdb.CellSecretEdit)
				} else {
					ctx = jobdb.WithCellSecretAdminCaller(ctx, "verified-fixture")
				}
			}
		}
		handler.ServeHTTP(writer, request.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	return server, calls
}
