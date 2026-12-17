package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"

	"github.com/colony-2/c2j/internal/workerscratch"
	"github.com/colony-2/jobdb/pkg/jobdb"
)

func spoolArtifact(name string, write func(io.Writer) error) (jobdb.Artifact, error) {
	root, err := workerscratch.New("spool")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root.Path, "data")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		err = errors.Join(write(file), file.Close())
	}
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	artifact := jobdb.NewArtifact(name, func() (io.ReadCloser, int64, error) {
		file, err := os.Open(path)
		return file, info.Size(), err
	}, root.Close)
	reader, err := artifact.Open()
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	if err := reader.Close(); err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return artifact, nil
}

func cleanupOutputArtifacts(logger *slog.Logger, artifacts []jobdb.Artifact) {
	for _, artifact := range artifacts {
		if _, err := artifact.ArtifactKey(); err == nil {
			continue
		}
		if err := artifact.Cleanup(); err != nil {
			logger.Warn("Could not clean abandoned task artifact", "error", err)
		}
	}
}

func sealOutputArtifacts(ctx context.Context, logger *slog.Logger, source []jobdb.Artifact, passThrough jobdb.Artifact) ([]jobdb.Artifact, error) {
	sealed := make([]jobdb.Artifact, 0, len(source))
	var originals []jobdb.Artifact
	defer func() { cleanupOutputArtifacts(logger, originals) }()
	var problems error
	for _, artifact := range source {
		if passThrough != nil && reflect.ValueOf(passThrough).Comparable() && artifact == passThrough {
			sealed = append(sealed, artifact)
			continue
		}
		if _, err := artifact.ArtifactKey(); err == nil {
			sealed = append(sealed, artifact)
			continue
		}
		originals = append(originals, artifact)
		copy, err := spoolArtifact(artifact.Name(), func(writer io.Writer) error {
			return artifact.WriteTo(ctx, writer)
		})
		if err != nil {
			problems = errors.Join(problems, fmt.Errorf("stage task artifact %q: %w", artifact.Name(), err))
			continue
		}
		sealed = append(sealed, copy)
	}
	return sealed, problems
}
