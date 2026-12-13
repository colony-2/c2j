package hookpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/colony-2/jobdb/pkg/jobdb"
	jobconfiguration "github.com/colony-2/jobdb/pkg/jobdb/configuration"
)

// CellLocalKey is reserved in cell-local configuration, not in the effective
// job configuration or the legacy repository-keyed namespace.
const CellLocalKey = "_c2j_hook_policy_local"

var ErrLocalEntryRequired = errors.New("no local hook entry: use set to provide a complete override, or clear to start with no grants")

var ErrTenantEntryNotFound = errors.New("no tenant hook entry to delete")

// DeleteTenantEntry is an editor operation, not a CLI capability edit.
const DeleteTenantEntry = "delete-tenant-entry"

// Editor uses the caller's authorized admin clients. Resolve a cell's name or
// alias to an immutable CellKey before reading or editing its policy.
type Editor struct {
	TenantAdmin jobdb.ConfigurationAdmin
	CellAdmin   jobdb.CellConfigurationAdmin
}

// PolicySnapshot contains the policy value and opaque revision of one scope.
// Nil Value means absent; literal JSON null is present but invalid. An empty
// CellID identifies the tenant defaults.
type PolicySnapshot struct {
	TenantID string          `json:"tenant_id"`
	CellID   string          `json:"cell_id,omitempty"`
	Revision string          `json:"revision"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// PolicyView contains independently read snapshots, not an atomic two-scope read.
type PolicyView struct {
	Tenant PolicySnapshot  `json:"tenant"`
	Cell   *PolicySnapshot `json:"cell,omitempty"`
}

type EffectiveEntry struct {
	Effective Entry  `json:"effective"`
	Source    string `json:"source"`
}

type PolicyEdit struct {
	Hook       string   `json:"hook"`
	Operation  string   `json:"operation"`
	Secrets    []string `json:"secrets,omitempty"`
	SubmitJobs bool     `json:"submit_jobs,omitempty"`
	Trust      Trust    `json:"trust,omitempty"`
	Replace    bool     `json:"replace,omitempty"`
	Entry      *Entry   `json:"entry,omitempty"`
}

func (editor Editor) ReadTenant(ctx context.Context, tenantID string) (PolicySnapshot, error) {
	if editor.TenantAdmin == nil {
		return PolicySnapshot{}, jobdb.ErrConfigurationUnavailable
	}
	if err := jobconfiguration.ValidateTenant(tenantID); err != nil {
		return PolicySnapshot{}, err
	}
	snapshot, err := editor.TenantAdmin.GetTenantConfiguration(ctx, tenantID)
	if err != nil {
		return PolicySnapshot{}, fmt.Errorf("read tenant hook policy: %w", err)
	}
	return PolicySnapshot{TenantID: tenantID, Revision: snapshot.Revision, Value: bytes.Clone(snapshot.Values[TenantKey])}, nil
}

func (editor Editor) ReadCell(ctx context.Context, key jobdb.CellKey) (PolicySnapshot, error) {
	if editor.CellAdmin == nil {
		return PolicySnapshot{}, jobdb.ErrScopedConfigurationUnsupported
	}
	if err := jobconfiguration.ValidateTenant(key.TenantID); err != nil {
		return PolicySnapshot{}, err
	}
	if key.CellID == "" {
		return PolicySnapshot{}, fmt.Errorf("cell ID required: %w", jobdb.ErrInvalidConfigurationRequest)
	}
	snapshot, err := editor.CellAdmin.GetCellConfiguration(ctx, key)
	if err != nil {
		return PolicySnapshot{}, fmt.Errorf("read cell hook policy: %w", err)
	}
	return PolicySnapshot{TenantID: key.TenantID, CellID: key.CellID, Revision: snapshot.Revision, Value: bytes.Clone(snapshot.Values[CellLocalKey])}, nil
}

func (editor Editor) ReadCellView(ctx context.Context, key jobdb.CellKey) (PolicyView, error) {
	local, err := editor.ReadCell(ctx, key)
	if err != nil {
		return PolicyView{}, err
	}
	tenant, err := editor.ReadTenant(ctx, key.TenantID)
	if err != nil {
		return PolicyView{}, err
	}
	return PolicyView{Tenant: tenant, Cell: &local}, nil
}

// Document validates the stored value without treating invalid data as absence.
// The cell document has no repository field; its binding is the CellKey.
func (snapshot PolicySnapshot) Document() (*Document, error) {
	if snapshot.Value == nil {
		return nil, nil
	}
	var document Document
	var err error
	key := TenantKey
	if snapshot.CellID == "" {
		if err = Decode(snapshot.Value, &document); err == nil {
			err = document.Validate("")
		}
	} else {
		key = CellLocalKey
		var local struct {
			Version int              `json:"version"`
			Hooks   map[string]Entry `json:"hooks"`
		}
		if err = Decode(snapshot.Value, &local); err == nil {
			document = Document{Version: local.Version, Hooks: local.Hooks}
			err = document.validateEntries()
		}
	}
	if err != nil {
		return nil, fmt.Errorf("invalid hook policy %s: %w", key, err)
	}
	return &document, nil
}

// Entries selects one hook, or all configured paths when hook is empty.
// Invalid data in either relevant scope prevents any effective result.
func (view PolicyView) Entries(hook string) (map[string]EffectiveEntry, error) {
	if view.Tenant.TenantID == "" || view.Tenant.CellID != "" || (view.Cell != nil && (view.Cell.CellID == "" || view.Tenant.TenantID != view.Cell.TenantID)) {
		return nil, fmt.Errorf("invalid hook policy scope: %w", jobdb.ErrInvalidConfigurationRequest)
	}
	tenant, err := view.Tenant.Document()
	if err != nil {
		return nil, err
	}
	var local *Document
	if view.Cell != nil {
		local, err = view.Cell.Document()
		if err != nil {
			return nil, err
		}
	}
	entries := map[string]EffectiveEntry{}
	selection := Snapshot{Tenant: tenant, Cell: local}
	add := func(path string) {
		entry, source := selection.Select(path)
		entries[path] = EffectiveEntry{Effective: entry, Source: source}
	}
	if hook != "" {
		if _, err := Path(hook); err != nil {
			return nil, err
		}
		add(hook)
		return entries, nil
	}
	for _, document := range []*Document{tenant, local} {
		if document != nil {
			for path := range document.Hooks {
				if _, seen := entries[path]; !seen {
					add(path)
				}
			}
		}
	}
	return entries, nil
}

// Apply edits only the supplied snapshot's scope and uses its revision without
// rereading or retrying. The returned snapshot is for the written scope only.
func (editor Editor) Apply(ctx context.Context, from PolicySnapshot, edit PolicyEdit) (PolicySnapshot, error) {
	if err := jobconfiguration.ValidateTenant(from.TenantID); err != nil {
		return PolicySnapshot{}, err
	}
	if from.Revision == "" {
		return PolicySnapshot{}, jobdb.ErrConfigurationConditionRequired
	}
	cell := from.CellID != ""
	if edit.Operation == DeleteTenantEntry && cell {
		return PolicySnapshot{}, fmt.Errorf("deleting a tenant hook entry requires a tenant snapshot: %w", jobdb.ErrInvalidConfigurationRequest)
	}
	if cell && editor.CellAdmin == nil {
		return PolicySnapshot{}, jobdb.ErrScopedConfigurationUnsupported
	}
	if !cell && editor.TenantAdmin == nil {
		return PolicySnapshot{}, jobdb.ErrConfigurationUnavailable
	}
	base, err := from.Document()
	if err != nil {
		return PolicySnapshot{}, err
	}
	var document Document
	if edit.Operation == DeleteTenantEntry {
		if _, err := Path(edit.Hook); err != nil {
			return PolicySnapshot{}, err
		}
		if base == nil {
			return PolicySnapshot{}, ErrTenantEntryNotFound
		}
		if _, exists := base.Hooks[edit.Hook]; !exists {
			return PolicySnapshot{}, ErrTenantEntryNotFound
		}
		delete(base.Hooks, edit.Hook)
		document = *base
	} else {
		document, err = editDocument(base, "", cell, edit)
		if err != nil {
			return PolicySnapshot{}, err
		}
	}
	key := jobdb.CellKey{TenantID: from.TenantID, CellID: from.CellID}
	result := PolicySnapshot{TenantID: from.TenantID, CellID: from.CellID}
	if cell && edit.Operation == "inherit" && len(document.Hooks) == 0 {
		result.Revision, err = editor.CellAdmin.RemoveCellConfigurationValue(ctx, jobdb.RemoveCellConfigurationValueRequest{
			CellKey: key, Name: CellLocalKey, ExpectedRevision: from.Revision,
		})
	} else if edit.Operation == DeleteTenantEntry && len(document.Hooks) == 0 {
		result.Revision, err = editor.TenantAdmin.RemoveTenantConfigurationValue(ctx, jobdb.RemoveTenantConfigurationValueRequest{
			TenantID: from.TenantID, Name: TenantKey, ExpectedRevision: &from.Revision,
		})
	} else {
		result.Value, err = json.Marshal(document)
		if err != nil {
			return PolicySnapshot{}, err
		}
		if err := jobconfiguration.ValidateValue(result.Value, jobdb.ConfigurationLimits{}); err != nil {
			return PolicySnapshot{}, err
		}
		if cell {
			result.Revision, err = editor.CellAdmin.SetCellConfigurationValue(ctx, jobdb.SetCellConfigurationValueRequest{
				CellKey: key, Name: CellLocalKey, Value: result.Value, ExpectedRevision: from.Revision,
			})
		} else {
			result.Revision, err = editor.TenantAdmin.SetTenantConfigurationValue(ctx, jobdb.SetTenantConfigurationValueRequest{
				TenantID: from.TenantID, Name: TenantKey, Value: result.Value, ExpectedRevision: &from.Revision,
			})
		}
	}
	if err != nil {
		return PolicySnapshot{}, err
	}
	return result, nil
}
