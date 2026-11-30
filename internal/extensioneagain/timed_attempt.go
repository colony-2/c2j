package extensioneagain

import (
	"context"
	"errors"
	"time"

	"github.com/colony-2/jobdb/pkg/jobdb"
)

const OriginalArtifactPrefix = "timed-original/"

var ErrEarlyAdmission = errors.New("timed extension retry is not yet eligible")

type TimedCheckpoint struct {
	Decision
	Selector  string
	Artifacts []jobdb.Artifact
}

type TimedProposal struct {
	Request   TimedRequest
	Selector  string
	StartedAt time.Time
	Artifacts []jobdb.Artifact
}

type TimedAttempt struct {
	Previous *TimedCheckpoint
	Admit    func(context.Context) error
	Proposal *TimedProposal
}

type timedAttemptKey struct{}

func WithTimedAttempt(ctx context.Context, attempt *TimedAttempt) context.Context {
	return context.WithValue(ctx, timedAttemptKey{}, attempt)
}

func TimedAttemptFrom(ctx context.Context) *TimedAttempt {
	attempt, _ := ctx.Value(timedAttemptKey{}).(*TimedAttempt)
	return attempt
}
