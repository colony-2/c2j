package swfruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
)

// SecretAdmin is JobDB's development secret-store administration capability.
// Remote clients currently expose this through the HTTP API only.
type SecretAdmin interface {
	SetDevSecret(context.Context, string, string, string) error
	RemoveDevSecret(context.Context, string, string) error
}

type bearerTransport struct{ token string }

func (t bearerTransport) RoundTrip(original *http.Request) (*http.Response, error) {
	request := original.Clone(original.Context())
	if t.token != "" {
		request.Header.Set("Authorization", "Bearer "+t.token)
	}
	var observed *linkedCancelResponse
	var capability *supersessionCapabilityResponse
	if request.Method == http.MethodPost {
		observed, _ = request.Context().Value(linkedCancelKey{}).(*linkedCancelResponse)
		if observed != nil {
			request.GetBody = nil
			observed.attempted = true
		}
	} else if request.Method == http.MethodGet && request.URL.Path == "/v1/capabilities/job-supersession" {
		if operation, ok := request.Context().Value(linkedCancelKey{}).(*linkedCancelResponse); ok {
			capability = operation.capability
		}
	}
	response, err := http.DefaultTransport.RoundTrip(request)
	if err == nil && observed != nil {
		observed.status = response.StatusCode
		response.Body = &cancelResponseBody{ReadCloser: response.Body, observed: observed}
	}
	if err == nil && capability != nil {
		capability.status = response.StatusCode
		capability.json = strings.Contains(response.Header.Get("Content-Type"), "json")
		if capability.status == http.StatusOK && capability.json {
			response.Body = &supersessionCapabilityBody{ReadCloser: response.Body, observed: capability}
		}
	}
	return response, err
}
func newHTTPClient() *http.Client {
	return &http.Client{Timeout: defaultHTTPTimeout, Transport: bearerTransport{os.Getenv("JOBDB_BEARER_TOKEN")}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// OpenCellSecretRemote connects to JobDB for cell lookup and protected secret administration.
func OpenCellSecretRemote(serverURL string) (*remote.Runtime, error) {
	return remote.New(serverURL, newHTTPClient())
}

type remoteSecretAdmin struct {
	client *http.Client
	base   string
}

func OpenTenantSecretAdmin(serverURL string) *remoteSecretAdmin {
	return &remoteSecretAdmin{client: newHTTPClient(), base: strings.TrimRight(serverURL, "/")}
}

func (admin *remoteSecretAdmin) ListDevSecretNames(ctx context.Context, tenant string) ([]string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, admin.endpoint(tenant, "list"), nil)
	if err != nil {
		return nil, errors.New("invalid secret administration request")
	}
	response, err := admin.client.Do(request)
	if err != nil {
		return nil, errors.New("secret administration unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("secret inventory failed (HTTP %d); this server must expose JobDB's tenant secret inventory on a trusted listener", response.StatusCode)
	}
	limit := jobdb.SecretLimits{}.WithDefaults().MaxResponseBytes
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, errors.New("could not read tenant secret inventory")
	}
	if int64(len(raw)) > limit {
		return nil, jobdb.ErrSecretRequestTooLarge
	}
	var names []string
	if !utf8.Valid(raw) || json.Unmarshal(raw, &names) != nil || names == nil {
		return nil, errors.New("invalid tenant secret inventory response")
	}
	for index, name := range names {
		if name == "" || (index > 0 && names[index-1] >= name) {
			return nil, errors.New("invalid tenant secret inventory response")
		}
	}
	return names, nil
}

func (admin *remoteSecretAdmin) endpoint(tenant, operation string) string {
	return admin.base + "/dev/v1/tenants/" + url.PathEscape(tenant) + "/secrets/" + operation
}

func (a *remoteSecretAdmin) SetDevSecret(ctx context.Context, tenant, name, value string) error {
	return a.secret(ctx, tenant, "set", name, value)
}
func (a *remoteSecretAdmin) RemoveDevSecret(ctx context.Context, tenant, name string) error {
	return a.secret(ctx, tenant, "remove", name, "")
}
func (a *remoteSecretAdmin) secret(ctx context.Context, tenant, op, name, value string) error {
	body := map[string]string{"name": name}
	if op == "set" {
		body["value"] = value
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint(tenant, op), bytes.NewReader(raw))
	if err != nil {
		return errors.New("invalid secret administration request")
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := a.client.Do(req)
	if err != nil {
		return errors.New("secret administration unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("supplied-secret storage failed (HTTP %d); this server must support JobDB's secret administration API, otherwise use secret_ref", response.StatusCode)
	}
	return nil
}
