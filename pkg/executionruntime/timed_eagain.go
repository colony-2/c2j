package executionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/colony-2/c2j/internal/extensioneagain"
	"github.com/colony-2/jobdb/pkg/jobdb"
	wf "github.com/colony-2/jobdb/pkg/workflow"
)

const timedKey = "extension_eagain_timed"

type timedRecord struct {
	extensioneagain.Decision
	Job        jobdb.JobKey `json:"job"`
	Invocation string       `json:"invocation"`
	Attempt    int          `json:"attempt"`
	Ordinal    int64        `json:"ordinal"`
	Selector   string       `json:"selector"`
	Original   int64        `json:"original_ordinal"`
	Checkpoint int64        `json:"checkpoint_ordinal"`
}

type timedPark struct {
	previous *timedRecord
	proposal *extensioneagain.TimedProposal
	task     wf.TaskContext
}

func timedRecordFor(ch jobdb.Chapter, key jobdb.JobKey) (*timedRecord, error) {
	body, ok := ch.Body.(jobdb.ExecutionChapter)
	if !ok {
		return nil, nil
	}
	decoded, err := jobdb.DecodeExecutionRecord(body.Record)
	if err != nil {
		return nil, err
	}
	if decoded.Kind != "checkpoint" || len(decoded.Payload) == 0 {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(decoded.Payload, &fields) != nil || fields[timedKey] == nil {
		return nil, nil
	}
	invalid := errors.New("invalid timed extension EAGAIN checkpoint chapter")
	var record timedRecord
	if json.Unmarshal(fields[timedKey], &record) != nil {
		return nil, invalid
	}
	if record.Version != 2 || record.Count < 1 || record.Step < 0 || record.Step > 5 || record.Original < 1 || record.Original > ch.Ordinal || record.Checkpoint < 0 || record.Checkpoint > ch.Ordinal ||
		record.Ordinal != ch.Ordinal || record.Job != key || record.Selector == "" || record.Invocation == "" || record.Attempt < 1 || record.RetryBefore.IsZero() || record.FailedAt.IsZero() ||
		(!record.EligibleAt.IsZero() && (!record.EligibleAt.Before(record.RetryBefore) || record.EligibleAt.Before(record.FailedAt))) {
		return nil, invalid
	}
	switch record.Mode {
	case extensioneagain.Persist:
		if record.Checkpoint != ch.Ordinal || !extensioneagain.ValidCheckpointID(record.CheckpointID) {
			return nil, invalid
		}
	case extensioneagain.Abandon:
		if record.CheckpointID != "" || record.Checkpoint == ch.Ordinal {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	if decoded.ID != record.attemptID() {
		return nil, invalid
	}
	return &record, nil
}

func (record *timedRecord) attemptID() string {
	return fmt.Sprintf("%s/attempt:%d", record.Invocation, record.Attempt)
}

func (l *lease) timedChapters(ctx context.Context) ([]jobdb.Chapter, error) {
	current, err := l.current()
	if err != nil {
		return nil, err
	}
	return l.runtime.ConsumerRuntime.ListChapters(ctx, jobdb.ListChaptersRequest{
		JobKey: current.Job().JobKey, LeaseID: current.LeaseID(), LeaseToken: current.LeaseToken(),
	})
}

func getTimedPointer(raw json.RawMessage) (int64, error) {
	var root map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &root) != nil || root["c2j"] == nil {
		return 0, nil
	}
	var ns map[string]json.RawMessage
	if err := json.Unmarshal(root["c2j"], &ns); err != nil {
		return 0, err
	}
	if ns[timedKey] == nil {
		return 0, nil
	}
	var ordinal int64
	if json.Unmarshal(ns[timedKey], &ordinal) != nil || ordinal <= 0 {
		return 0, errors.New("invalid timed extension EAGAIN checkpoint pointer")
	}
	return ordinal, nil
}

func latestTimedRecord(chapters []jobdb.Chapter, task wf.TaskContext, pointer int64) (*timedRecord, error) {
	var latest *timedRecord
	seenPointer := pointer == 0
	for _, ch := range chapters {
		record, err := timedRecordFor(ch, task.JobKey)
		if err != nil {
			return nil, err
		}
		if record == nil {
			continue
		}
		if ch.Ordinal == pointer {
			seenPointer = true
		}
		if record.Invocation == task.InvocationID && record.Attempt == task.AttemptNumber {
			if latest == nil && (record.Count != 1 || record.Original != record.Ordinal) {
				return nil, errors.New("missing original timed extension EAGAIN decision")
			}
			if latest != nil && (record.Count != latest.Count+1 || record.Original != latest.Original || record.Selector != latest.Selector || record.RetryBefore.After(latest.RetryBefore)) {
				return nil, errors.New("inconsistent timed extension EAGAIN checkpoint history")
			}
			if record.Mode == extensioneagain.Abandon && ((latest == nil && record.Checkpoint != 0) || (latest != nil && record.Checkpoint != latest.Checkpoint)) {
				return nil, errors.New("timed extension EAGAIN abandon changed the retained checkpoint")
			}
			latest = record
		}
	}
	if !seenPointer {
		return nil, errors.New("timed extension EAGAIN pointer has no checkpoint chapter")
	}
	return latest, nil
}

func (l *lease) artifactFromStored(ctx context.Context, ordinal int64, entry jobdb.StoredArtifact, logicalName string) jobdb.Artifact {
	key := l.Job().JobKey
	art := jobdb.NewArtifact(logicalName, func() (io.ReadCloser, int64, error) {
		reader, err := l.runtime.ConsumerRuntime.OpenArtifact(ctx, jobdb.ArtifactRef{JobKey: key, Ordinal: ordinal, Name: entry.Name, Digest: entry.Digest})
		if err != nil {
			return nil, 0, err
		}
		stream, err := reader.Open()
		return stream, reader.Size(), err
	}, nil)
	jobdb.AssignArtifactKey(art, jobdb.ArtifactKey{JobId: key.JobId, TaskOrdinal: ordinal, Name: logicalName, SizeBytes: entry.Size})
	return art
}

func (r *Runtime) PutChapter(ctx context.Context, req jobdb.PutChapterRequest) error {
	r.mu.Lock()
	l := r.leases[req.Ref.JobKey]
	r.mu.Unlock()
	if l != nil {
		l.historyWrite.Lock()
		defer l.historyWrite.Unlock()
		if l.timedSealed && req.LeaseID == l.LeaseID() {
			return jobdb.ErrExecutionLeaseLost
		}
	}
	return r.ConsumerRuntime.PutChapter(ctx, req)
}

func (l *lease) timedIncompatibility(record *timedRecord) error {
	return &jobdb.AppError{Payload: jobdb.AppErrorPayload{
		Message: "[timed_eagain_incompatible] The route cannot resume a saved timed extension retry.",
		Level:   "error", Attrs: map[string]any{"code": "timed_eagain_incompatible", "selector": record.Selector, "stage": "retry_admission"},
	}}
}

func (w *guardedTask) timedAdmission(local context.Context, task wf.TaskContext, l *lease) (*extensioneagain.TimedAttempt, *timedRecord, bool, error) {
	if w.Name() != "extension_execution:extension_execution" || task.InvocationID == "" || task.AttemptNumber < 1 {
		return nil, nil, false, nil
	}
	current, err := l.current()
	if err != nil {
		return nil, nil, false, err
	}
	support, workerSupports := w.TaskWorker.(interface{ SupportsTimedEAGAIN() bool })
	compatible := workerSupports && support.SupportsTimedEAGAIN() && current.ExecutionState().TaskWait == nil && current.Route() == (jobdb.Route{JobType: current.Route().JobType})
	pointer, err := getTimedPointer(current.ClientPayload())
	if err != nil {
		return nil, nil, false, continuationError(err)
	}
	chapters, err := l.timedChapters(local)
	if err != nil {
		return nil, nil, false, continuationError(err)
	}
	previous, err := latestTimedRecord(chapters, task, pointer)
	if err != nil {
		return nil, nil, false, continuationError(err)
	}
	admit := func(ctx context.Context) error {
		if err := context.Cause(task.Context()); err != nil {
			return err
		}
		if _, err := l.current(); err != nil {
			return continuationError(err)
		}
		now := time.Now()
		if w.runtime.timedAdmissionClock != nil {
			now = w.runtime.timedAdmissionClock()
		}
		return timedAdmissible(ctx, previous, now)
	}
	if err := admit(local); err != nil {
		var expired *extensioneagain.AdmissionExpired
		if errors.As(err, &expired) {
			err = timedApplicationError(expired)
		}
		return nil, nil, false, err
	}
	if previous == nil {
		if w.runtime.EnableTimedEAGAIN && compatible {
			return &extensioneagain.TimedAttempt{Admit: admit}, nil, false, nil
		}
		return nil, nil, false, nil
	}
	if !compatible {
		return nil, nil, false, l.timedIncompatibility(previous)
	}
	if time.Now().Before(previous.EligibleAt) {
		_, err := l.timedYield(task, previous, nil)
		return nil, nil, true, err
	}
	ordinal, prefix := previous.Ordinal, ""
	if previous.Mode == extensioneagain.Abandon {
		ordinal, prefix = previous.Original, extensioneagain.OriginalArtifactPrefix
	}
	var artifacts []jobdb.Artifact
	for _, ch := range chapters {
		if ch.Ordinal != ordinal {
			continue
		}
		for _, entry := range ch.Artifacts {
			logicalName, original := strings.CutPrefix(entry.Name, extensioneagain.OriginalArtifactPrefix)
			if (original && prefix != "") || (!original && prefix == "") {
				artifacts = append(artifacts, l.artifactFromStored(local, ordinal, entry, logicalName))
			}
		}
	}
	return &extensioneagain.TimedAttempt{Previous: &extensioneagain.TimedCheckpoint{Decision: previous.Decision, Selector: previous.Selector, Artifacts: artifacts}, Admit: admit}, previous, false, nil
}

func (r *Runtime) PendingTimedEAGAIN(ctx context.Context, job jobdb.JobKey) (bool, error) {
	chapters, err := r.ConsumerRuntime.ListChapters(ctx, jobdb.ListChaptersRequest{JobKey: job})
	if err != nil {
		return false, err
	}
	pending := make(map[string]bool)
	for _, chapter := range chapters {
		record, err := timedRecordFor(chapter, job)
		if err != nil {
			return false, err
		}
		if record != nil {
			pending[record.attemptID()] = true
		} else if body, ok := chapter.Body.(jobdb.ExecutionChapter); ok {
			outcome, err := jobdb.DecodeExecutionRecord(body.Record)
			if err != nil {
				return false, err
			}
			if outcome.Kind == "result" {
				delete(pending, outcome.ID)
			}
		}
	}
	return len(pending) != 0, nil
}

func timedApplicationError(expired *extensioneagain.AdmissionExpired) error {
	return &jobdb.AppError{Payload: jobdb.AppErrorPayload{Message: expired.Error(), Level: "error", Attrs: expired.FailureAttributes()}}
}

func timedAdmissible(ctx context.Context, record *timedRecord, now time.Time) error {
	if stop := context.Cause(ctx); stop != nil {
		return stop
	}
	if record != nil && (record.EligibleAt.IsZero() || !now.Before(record.RetryBefore)) {
		return &extensioneagain.AdmissionExpired{Decision: record.Decision}
	}
	return nil
}

func (l *lease) timedYield(task wf.TaskContext, record *timedRecord, proposal *extensioneagain.TimedProposal) (jobdb.TaskData, error) {
	if err := context.Cause(task.Context()); err != nil {
		return nil, err
	}
	l.runtime.mu.Lock()
	l.pendingTimed = &timedPark{previous: record, proposal: proposal, task: task}
	l.runtime.mu.Unlock()
	err := task.Yield(task.Context(), wf.YieldRequest{Reschedule: jobdb.RescheduleExecutionRequest{NextRoute: jobdb.Route{JobType: l.Route().JobType}}})
	if wf.IsExecutionSuspended(err) {
		return nil, err
	}
	return l.blockExecution(continuationError(errors.Join(errors.New("timed extension EAGAIN handoff was not acknowledged"), err)))
}

func (l *lease) prepareTimedReschedule(ctx context.Context, req jobdb.RescheduleExecutionRequest, pending *timedPark) (jobdb.RescheduleExecutionRequest, error) {
	if stop := context.Cause(ctx); stop != nil {
		return req, stop
	}
	current, err := l.current()
	if err != nil {
		return req, err
	}
	committed := pending.previous
	if proposal := pending.proposal; proposal != nil {
		chapters, err := l.timedChapters(ctx)
		if err != nil || len(chapters) == 0 {
			return req, errors.Join(errors.New("cannot locate timed extension retry history"), err)
		}
		ordinal := chapters[len(chapters)-1].Ordinal + 1
		var previous *extensioneagain.Decision
		next := timedRecord{Job: pending.task.JobKey, Invocation: pending.task.InvocationID, Attempt: pending.task.AttemptNumber, Ordinal: ordinal, Original: ordinal, Selector: proposal.Selector}
		if committed != nil {
			previous = &committed.Decision
			next.Original = committed.Original
			next.Checkpoint = committed.Checkpoint
			if committed.Selector != next.Selector {
				return req, errors.New("timed extension retry selector changed")
			}
		}
		if proposal.Request.Mode == extensioneagain.Persist {
			next.Checkpoint = ordinal
		}
		deadline, _ := pending.task.Context().Deadline()
		history, err := l.waitHistory(ctx)
		if err != nil {
			return req, err
		}
		bounds := waitGate{Invocation: next.Invocation, Attempt: next.Attempt}
		if err := bindDeadline(history, &bounds); err != nil {
			return req, err
		}
		if bounds.Deadline != nil && (deadline.IsZero() || bounds.Deadline.Before(deadline)) {
			deadline = *bounds.Deadline
		}
		draw := l.runtime.timedJitterDraw
		if draw == nil {
			draw = rand.Int64N
		}
		decision, err := extensioneagain.Select(proposal.Request, previous, proposal.StartedAt, time.Now(), deadline, draw)
		if err != nil {
			return req, err
		}
		next.Decision = decision
		payload, err := json.Marshal(map[string]timedRecord{timedKey: next})
		if err != nil {
			return req, err
		}
		at := time.Now().UTC()
		record, err := json.Marshal(jobdb.ExecutionRecord{Version: jobdb.ExecutionPatternVersion, Kind: "checkpoint", ID: next.attemptID(), At: at, Payload: payload})
		if err != nil {
			return req, err
		}
		uploads := make([]jobdb.ArtifactUpload, 0, len(proposal.Artifacts))
		for _, art := range proposal.Artifacts {
			uploads = append(uploads, jobdb.ArtifactUpload{Name: art.Name(), Size: art.Size(), Open: art.Open})
		}
		request := jobdb.PutChapterRequest{LeaseID: current.LeaseID(), LeaseToken: current.LeaseToken(), Ref: jobdb.ChapterRef{JobKey: next.Job, Ordinal: ordinal}, ArtifactUploads: uploads,
			Chapter: jobdb.Chapter{Ordinal: ordinal, TaskType: "__execution__", CreatedAt: at, Body: jobdb.ExecutionChapter{Record: record}},
		}
		l.timedSealed = true
		if err := l.runtime.ConsumerRuntime.PutChapter(ctx, request); err != nil {
			got, readErr := l.timedChapters(ctx)
			if readErr != nil || len(got) == 0 || got[len(got)-1].Ordinal != ordinal {
				return req, errors.Join(err, readErr)
			}
			saved, readErr := timedRecordFor(got[len(got)-1], next.Job)
			if readErr != nil || saved == nil || *saved != next {
				return req, errors.Join(err, readErr)
			}
		}
		committed = &next
	}
	if stop := context.Cause(ctx); stop != nil {
		return req, stop
	}
	if committed == nil {
		return req, errors.New("no committed timed extension retry")
	}
	now := time.Now().UTC()
	when := committed.EligibleAt
	if when.Before(now) || !when.Before(committed.RetryBefore) {
		when = now
	}
	req.WaitUntil = &when
	value, err := json.Marshal(map[string]any{"c2j": map[string]any{timedKey: committed.Ordinal}})
	if err != nil {
		return req, err
	}
	revision := current.ClientPayloadRevision()
	req.ClientPayloadUpdate = &jobdb.ClientPayloadUpdate{Mode: "patch", Value: value, ExpectedRevision: &revision}
	return req, nil
}
