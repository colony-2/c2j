package localruntime

import (
	"context"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

type adminCellConfiguration struct {
	admin jobdb.CellConfigurationAdmin
}

// NewAdminCellConfiguration adapts the cell-configuration port for trusted
// embedded administration. It is not exposed through the worker runtime.
func NewAdminCellConfiguration(admin jobdb.CellConfigurationAdmin) jobdb.CellConfigurationAdmin {
	return adminCellConfiguration{admin: admin}
}

func embeddedConfigurationContext(ctx context.Context, tenantID string) context.Context {
	return jobdb.WithTenantConfigurationPolicy(ctx, func(tenant string, action jobdb.TenantConfigurationAction) bool {
		return tenant == tenantID && (action == jobdb.TenantConfigurationRead || action == jobdb.TenantConfigurationSet || action == jobdb.TenantConfigurationRemove)
	})
}

func (adapter adminCellConfiguration) GetCellConfiguration(ctx context.Context, key jobdb.CellKey) (jobdb.ConfigurationSnapshot, error) {
	return adapter.admin.GetCellConfiguration(embeddedConfigurationContext(ctx, key.TenantID), key)
}

func (adapter adminCellConfiguration) SetCellConfigurationValue(ctx context.Context, request jobdb.SetCellConfigurationValueRequest) (string, error) {
	return adapter.admin.SetCellConfigurationValue(embeddedConfigurationContext(ctx, request.TenantID), request)
}

func (adapter adminCellConfiguration) RemoveCellConfigurationValue(ctx context.Context, request jobdb.RemoveCellConfigurationValueRequest) (string, error) {
	return adapter.admin.RemoveCellConfigurationValue(embeddedConfigurationContext(ctx, request.TenantID), request)
}
