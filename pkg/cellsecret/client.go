// Package cellsecret administers explicit cell secret overrides by project and
// immutable cell ID. It does not read secret values or manage project defaults.
package cellsecret

import (
	"context"
	"strings"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

// Client uses only JobDB's protected cell secret administration capability.
type Client struct {
	admin jobdb.CellSecretAdmin
}

// New binds a protected JobDB capability, such as an authenticated remote
// client. The caller supplies the request context; New does not grant access.
func New(admin jobdb.CellSecretAdmin) Client {
	return Client{admin: admin}
}

// SetOptions supplies an optional condition for an atomic set. ExpectedRevision
// is the unquoted metadata revision; it cannot be combined with IfAbsent.
type SetOptions struct {
	ExpectedRevision string
	IfAbsent         bool
}

// RemoveOptions supplies an optional unquoted revision for an atomic remove.
type RemoveOptions struct {
	ExpectedRevision string
}

// List returns metadata for explicit overrides, not inherited project secrets.
func (client Client) List(ctx context.Context, projectID, cellID string) ([]jobdb.CellSecretOverride, error) {
	key, err := client.key(projectID, cellID)
	if err != nil {
		return nil, err
	}
	return client.admin.ListCellSecretOverrides(ctx, key)
}

// Set stores an explicit override and returns its metadata. A failed condition
// satisfies errors.Is(err, jobdb.ErrCellSecretPreconditionFailed).
func (client Client) Set(ctx context.Context, projectID, cellID, name, value string, options SetOptions) (jobdb.CellSecretOverride, error) {
	key, err := client.key(projectID, cellID)
	if err != nil {
		return jobdb.CellSecretOverride{}, err
	}
	if options.IfAbsent && options.ExpectedRevision != "" {
		return jobdb.CellSecretOverride{}, jobdb.ErrInvalidSecretRequest
	}
	return client.admin.SetCellSecretOverride(ctx, jobdb.SetCellSecretOverrideRequest{
		CellKey: key, Name: name, Value: value, IfAbsent: options.IfAbsent, ExpectedRevision: options.ExpectedRevision,
	})
}

// Remove deletes an explicit override without changing project defaults. A
// failed revision check satisfies errors.Is(err, jobdb.ErrCellSecretPreconditionFailed).
func (client Client) Remove(ctx context.Context, projectID, cellID, name string, options RemoveOptions) error {
	key, err := client.key(projectID, cellID)
	if err != nil {
		return err
	}
	return client.admin.RemoveCellSecretOverride(ctx, jobdb.RemoveCellSecretOverrideRequest{
		CellKey: key, Name: name, ExpectedRevision: options.ExpectedRevision,
	})
}

func (client Client) key(projectID, cellID string) (jobdb.CellKey, error) {
	if client.admin == nil {
		return jobdb.CellKey{}, jobdb.ErrCellSecretAdminUnsupported
	}
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(cellID) == "" {
		return jobdb.CellKey{}, jobdb.ErrInvalidSecretRequest
	}
	return jobdb.CellKey{TenantID: projectID, CellID: cellID}, nil
}
