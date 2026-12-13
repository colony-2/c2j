package swfruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/colony-2/c2j/internal/localruntime"
	"github.com/colony-2/c2j/pkg/jobdbschema"
	"github.com/colony-2/jobdb/pkg/jobdb"
	remoteruntime "github.com/colony-2/jobdb/pkg/jobdb/runtime/remote"
	sqliteruntime "github.com/colony-2/jobdb/pkg/jobdb/runtime/sqlite"
	jobworkflow "github.com/colony-2/jobdb/pkg/workflow"
	"golang.org/x/sys/unix"
)

const (
	embedScheme            = "embed"
	defaultHTTPTimeout     = 30 * time.Second
	defaultSetupTimeout    = 45 * time.Second
	defaultShutdownTimeout = 10 * time.Second
)

type Handle struct {
	Runtime           jobdb.ConsumerRuntime
	CellRestore       jobdb.CellRestoreRuntime
	Engine            jobworkflow.Engine
	Configuration     jobdb.ConfigurationAdmin
	CellConfiguration jobdb.CellConfigurationAdmin
	Secrets           SecretAdmin
	// ImportLease is available for remote runtimes. It never claims work.
	ImportLease func(context.Context, remoteruntime.LeaseCapability) (jobdb.RenewableExecutionLease, error)
	cleanup     func() error
}

func (h *Handle) Cleanup() error {
	if h == nil || h.cleanup == nil {
		return nil
	}
	return h.cleanup()
}

func Open(ctx context.Context, swfURL string) (*Handle, error) {
	return open(ctx, swfURL, "")
}

func OpenWorker(ctx context.Context, swfURL string, workerTenantID string) (*Handle, error) {
	workerTenantID = strings.TrimSpace(workerTenantID)
	if workerTenantID == "" {
		return nil, fmt.Errorf("worker tenant ID is required")
	}
	return open(ctx, swfURL, workerTenantID)
}

func open(ctx context.Context, swfURL string, workerTenantID string) (*Handle, error) {
	swfURL = strings.TrimSpace(swfURL)
	if swfURL == "" {
		return nil, fmt.Errorf("JobDB runtime URL is required")
	}

	parsed, err := url.Parse(swfURL)
	if err != nil {
		return nil, fmt.Errorf("parse JobDB runtime URL: %w", err)
	}

	switch parsed.Scheme {
	case embedScheme:
		return openEmbed(ctx, parsed, swfURL, workerTenantID)
	case "http", "https":
		return openRemote(swfURL, workerTenantID)
	default:
		return nil, fmt.Errorf("unsupported JobDB runtime URL %q", swfURL)
	}
}

func openRemote(swfURL string, workerTenantID string) (*Handle, error) {
	client := newHTTPClient()
	baseRuntime, err := remoteruntime.New(swfURL, client)
	if err != nil {
		return nil, fmt.Errorf("create remote runtime: %w", err)
	}
	runtime := withChapterVisibility(baseRuntime)

	builder := jobworkflow.NewEngineBuilder().WithRuntime(runtime).WithLogger(slog.Default())
	if workerTenantID != "" {
		builder = builder.WithWorkerTenantId(workerTenantID)
	}
	engine, err := builder.BuildEngine()
	if err != nil {
		return nil, fmt.Errorf("build engine: %w", err)
	}
	engine, err = schemaAwareEngine(engine, runtime)
	if err != nil {
		return nil, err
	}

	var cellConfiguration jobdb.CellConfigurationAdmin
	if workerTenantID == "" {
		cellConfiguration = baseRuntime
	}
	return &Handle{
		Runtime:           runtime,
		CellRestore:       baseRuntime,
		Engine:            engine,
		ImportLease:       baseRuntime.ImportLease,
		Configuration:     baseRuntime,
		CellConfiguration: cellConfiguration,
		Secrets:           &remoteSecretAdmin{client: client, base: strings.TrimRight(swfURL, "/")},
		cleanup:           func() error { return nil },
	}, nil
}

func openEmbed(ctx context.Context, parsed *url.URL, rawURL string, workerTenantID string) (*Handle, error) {
	if parsed == nil {
		return nil, fmt.Errorf("parse JobDB runtime URL: missing parsed URL")
	}
	if parsed.Host != "" || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, fmt.Errorf("unsupported JobDB runtime URL %q: only embed:/// is supported", rawURL)
	}

	root, err := resolveEmbedRoot()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir embed root %s: %w", root, err)
	}

	lock, err := acquireEmbedLock(root)
	if err != nil {
		return nil, err
	}

	cleanupOnErr := func(err error) (*Handle, error) {
		return nil, errors.Join(err, lock.close())
	}

	setupCtx := ctx
	if setupCtx == nil {
		setupCtx = context.Background()
	}
	setupCtx, cancel := context.WithTimeout(setupCtx, defaultSetupTimeout)
	defer cancel()

	if err := prepareEmbedProjects(setupCtx, root); err != nil {
		return cleanupOnErr(fmt.Errorf("prepare embedded projects: %w", err))
	}
	baseRuntime, err := sqliteruntime.NewFromConfig(setupCtx, sqliteruntime.Config{
		DBPath: filepath.Join(root, "swf.db"),
	})
	if err != nil {
		return cleanupOnErr(fmt.Errorf("build sqlite runtime: %w", err))
	}
	runtime := withChapterVisibility(localruntime.New(baseRuntime))

	builder := jobworkflow.NewEngineBuilder().WithRuntime(runtime).WithLogger(slog.Default())
	if workerTenantID != "" {
		builder = builder.WithWorkerTenantId(workerTenantID)
	}
	engine, err := builder.BuildEngine()
	if err != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer shutdownCancel()
		return nil, errors.Join(
			fmt.Errorf("build engine: %w", err),
			baseRuntime.Close(shutdownCtx),
			lock.close(),
		)
	}
	engine, err = schemaAwareEngine(engine, runtime)
	if err != nil {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer shutdownCancel()
		return nil, errors.Join(
			err,
			baseRuntime.Close(shutdownCtx),
			lock.close(),
		)
	}

	var restore jobdb.CellRestoreRuntime
	var cellConfiguration jobdb.CellConfigurationAdmin
	if workerTenantID == "" {
		restore = localruntime.NewAdminCellRestore(baseRuntime)
		cellConfiguration = localruntime.NewAdminCellConfiguration(baseRuntime)
	}
	return &Handle{
		Runtime:           runtime,
		CellRestore:       restore,
		Engine:            engine,
		Configuration:     baseRuntime,
		CellConfiguration: cellConfiguration,
		Secrets:           baseRuntime,
		cleanup: func() error {
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
			defer shutdownCancel()
			return errors.Join(
				baseRuntime.Close(shutdownCtx),
				lock.close(),
			)
		},
	}, nil
}

func schemaAwareEngine(engine jobworkflow.Engine, runtime jobdb.ConsumerRuntime) (jobworkflow.Engine, error) {
	registry, ok := runtime.(jobdb.JobSchemaRegistry)
	if !ok {
		return nil, fmt.Errorf("jobdb schema registry is unavailable")
	}
	return jobdbschema.WorkflowEngine{
		Engine:   engine,
		Registry: registry,
	}, nil
}

func resolveEmbedRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for embedded JobDB runtime: %w", err)
	}
	return filepath.Join(home, ".c2", "embed", "default"), nil
}

type embedLock struct {
	file *os.File
}

func acquireEmbedLock(root string) (*embedLock, error) {
	return lockEmbedRoot(root, true)
}

func lockEmbedRoot(root string, writeOwner bool) (*embedLock, error) {
	lockPath := filepath.Join(root, "lock")
	flags := os.O_RDONLY
	if writeOwner {
		flags = os.O_RDWR | os.O_CREATE
	}
	file, err := os.OpenFile(lockPath, flags, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open runtime lock %s: %w", lockPath, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("embedded JobDB runtime at %s is already in use", root)
		}
		return nil, fmt.Errorf("lock runtime file %s: %w", lockPath, err)
	}
	if !writeOwner {
		return &embedLock{file: file}, nil
	}
	if err := file.Truncate(0); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("truncate runtime lock %s: %w", lockPath, err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("rewind runtime lock %s: %w", lockPath, err)
	}
	if _, err := fmt.Fprintf(file, "pid=%d\n", os.Getpid()); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("write runtime lock %s: %w", lockPath, err)
	}
	return &embedLock{file: file}, nil
}

func (l *embedLock) close() error {
	if l == nil {
		return nil
	}
	var err error
	if l.file != nil {
		err = errors.Join(
			unix.Flock(int(l.file.Fd()), unix.LOCK_UN),
			l.file.Close(),
		)
	}
	return err
}
