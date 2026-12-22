package celltest

import (
	"context"
	"fmt"
	"os"

	"github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
)

func RetireSQLiteFixture(ctx context.Context, path string) error {
	if _, err := sqlite.CheckGoalRetirement(ctx, path); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	backup := path + ".backup"
	if err := os.WriteFile(backup, data, 0600); err != nil {
		return err
	}
	report, err := sqlite.RetireGoals(ctx, path, sqlite.RetirementOptions{Backup: backup, WritersStopped: true})
	if err != nil {
		return err
	}
	const pinnedFormat = 17
	if report.CommittedFormat != pinnedFormat {
		return fmt.Errorf("test fixture did not reach SQLite format %d: %d", pinnedFormat, report.CommittedFormat)
	}
	return nil
}
