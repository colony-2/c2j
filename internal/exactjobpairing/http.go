package exactjobpairing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	"github.com/segmentio/ksuid"
	"github.com/stretchr/testify/require"
)

const PostgresURL = "C2J_EXACT_JOB_TEST_URL"
const DenyJobHeader = "X-Pairing-Deny-Job"

type Endpoint struct {
	URL    string
	Tenant string
}

func Open(t *testing.T, backend string) Endpoint {
	t.Helper()
	if backend == "postgres" {
		url := os.Getenv(PostgresURL)
		require.NotEmpty(t, url, "explicit PostgreSQL pairing requires %s", PostgresURL)
		client, err := remote.New(url, nil)
		require.NoError(t, err)
		name := "pair-" + strings.ToLower(ksuid.New().String())
		project, err := client.CreateProject(t.Context(), jobdb.CreateProjectRequest{Name: name, RequestID: name})
		require.NoError(t, err)
		return Endpoint{URL: url, Tenant: project.Project.ID}
	}
	ctx := celltest.Context(context.Background())
	database, err := sqlite.NewFromConfig(ctx, sqlite.Config{DBPath: filepath.Join(t.TempDir(), "jobs.db"), Projects: celltest.UnrestrictedProjects{}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close(ctx)) })
	handler, err := remote.NewConsumerServerWithOptions(database, remote.ServerOptions{LeaseTokenSigningKey: []byte("test-only-c2j-pairing-signing-key"), LeaseTokenAudience: "c2j-pairing"})
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		ctx := jobdb.WithJobCancellationAuthorizer(celltest.Context(request.Context()), func(context.Context, jobdb.JobKey) error { return nil })
		denied := request.Header.Get(DenyJobHeader)
		ctx = jobdb.WithJobReadAuthorizer(ctx, func(_ context.Context, key jobdb.JobKey) error {
			for _, job := range strings.Split(denied, ",") {
				if job == key.JobId {
					return jobdb.ErrCellForbidden
				}
			}
			return nil
		})
		handler.ServeHTTP(writer, request.WithContext(ctx))
	}))
	t.Cleanup(server.Close)
	return Endpoint{URL: server.URL, Tenant: "tenant"}
}

type TransportFunc func(*http.Request) (*http.Response, error)

func (transport TransportFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func (endpoint Endpoint) Client(t *testing.T, transport http.RoundTripper) *remote.Runtime {
	t.Helper()
	client, err := remote.New(endpoint.URL, &http.Client{Transport: transport})
	require.NoError(t, err)
	return client
}
