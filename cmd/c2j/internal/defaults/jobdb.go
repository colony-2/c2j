package defaults

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/colony-2/c2j/internal/jobdbtarget"
	configpkg "github.com/colony-2/c2j/pkg/config"
)

type JobDBTarget = jobdbtarget.Target

func ResolveJobDBTarget(ctx context.Context, workingDir string, explicit string) (JobDBTarget, error) {
	return resolveJobDBTarget(ctx, workingDir, explicit, jobdbtarget.Parse, (*configpkg.ProjectConfig).JobDBURI)
}

func ResolveExactJobDBTarget(ctx context.Context, workingDir string, explicit string) (JobDBTarget, error) {
	return resolveJobDBTarget(ctx, workingDir, explicit, jobdbtarget.ParseExactTenant, (*configpkg.ProjectConfig).ExactJobDBURI)
}

func ResolveProjectCatalogTarget(ctx context.Context, workingDir string, explicit string) (JobDBTarget, error) {
	return resolveJobDBTarget(ctx, workingDir, explicit, jobdbtarget.ParseCatalog, (*configpkg.ProjectConfig).JobDBURI)
}

func resolveJobDBTarget(ctx context.Context, workingDir, explicit string, parse func(string) (JobDBTarget, error), configURI func(*configpkg.ProjectConfig, context.Context) (string, error)) (JobDBTarget, error) {
	raw := explicit
	if strings.TrimSpace(raw) == "" {
		raw = os.Getenv(JobDBEnv)
	}
	if strings.TrimSpace(raw) == "" {
		cfg, err := loadProjectConfig(workingDir)
		if err != nil {
			return JobDBTarget{}, err
		}
		if cfg != nil {
			raw, err = configURI(cfg, ctx)
			if err != nil {
				return JobDBTarget{}, err
			}
		}
	}
	if strings.TrimSpace(raw) == "" {
		return JobDBTarget{}, nil
	}
	return parse(raw)
}

func ParseJobDBURI(raw string) (JobDBTarget, error) { return jobdbtarget.Parse(raw) }

func IsEmbeddedJobDBURI(raw string) bool { return jobdbtarget.IsEmbeddedJobDBURI(raw) }

func loadProjectConfig(workingDir string) (*configpkg.ProjectConfig, error) {
	workingDir = strings.TrimSpace(workingDir)
	if workingDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		workingDir = cwd
	}

	cfg, err := configpkg.LoadProjectConfig(workingDir)
	if err != nil {
		if errors.Is(err, configpkg.ErrConfigNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return cfg, nil
}
