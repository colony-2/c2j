package extensioneagain

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/colony-2/c2j/internal/jsonexact"
)

const TimedCapabilityEnv = "C2J_EXTENSION_EAGAIN_TIMED_VERSION"
const TimedVersion = 2

type TimedRequest struct {
	Version      int             `json:"version"`
	Mode         string          `json:"mode"`
	FailedAt     time.Time       `json:"failed_at"`
	RetryBefore  time.Time       `json:"retry_before"`
	NotBefore    *time.Time      `json:"not_before,omitempty"`
	NextInputs   *map[string]any `json:"next_inputs,omitempty"`
	CheckpointID string          `json:"checkpoint_id,omitempty"`
}

type TimedControl struct{ Request TimedRequest }

func (*TimedControl) Error() string { return "extension requested timed EAGAIN" }

var rfc3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func DecodeTimed(raw []byte, limit int) (TimedRequest, error) {
	bad := errors.New("invalid timed extension EAGAIN response")
	if len(raw) > limit || !utf8.Valid(raw) || !json.Valid(raw) {
		return TimedRequest{}, bad
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if checkValue(decoder) != nil {
		return TimedRequest{}, bad
	}
	var envelope, fields map[string]json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || len(envelope) != 1 || json.Unmarshal(envelope["eagain"], &fields) != nil {
		return TimedRequest{}, bad
	}
	for key, value := range fields {
		if bytes.Equal(value, []byte("null")) {
			return TimedRequest{}, bad
		}
		switch key {
		case "version", "mode", "next_inputs", "checkpoint_id":
		case "failed_at", "retry_before", "not_before":
			var timestamp string
			if json.Unmarshal(value, &timestamp) != nil || !rfc3339.MatchString(timestamp) {
				return TimedRequest{}, bad
			}
		default:
			return TimedRequest{}, bad
		}
	}
	var request TimedRequest
	if jsonexact.Unmarshal(envelope["eagain"], &request) != nil || request.Version != TimedVersion || request.FailedAt.IsZero() || request.RetryBefore.IsZero() {
		return TimedRequest{}, bad
	}
	switch request.Mode {
	case Persist:
		if request.NextInputs == nil || !ValidCheckpointID(request.CheckpointID) {
			return TimedRequest{}, bad
		}
	case Abandon:
		if fields["next_inputs"] != nil || fields["checkpoint_id"] != nil {
			return TimedRequest{}, bad
		}
	default:
		return TimedRequest{}, bad
	}
	return request, nil
}

func ValidCheckpointID(id string) bool {
	decoded, err := hex.DecodeString(id)
	return err == nil && len(decoded) == 32
}

type TimedResume struct {
	Version      int       `json:"version"`
	Mode         string    `json:"mode"`
	Count        uint64    `json:"count"`
	EligibleAt   time.Time `json:"eligible_at"`
	RetryBefore  time.Time `json:"retry_before"`
	CheckpointID string    `json:"checkpoint_id,omitempty"`
}

type Decision struct {
	TimedResume
	Step     int       `json:"pacing_step"`
	FailedAt time.Time `json:"failed_at"`
}

var jitterBands = [...]struct{ min, max time.Duration }{
	{13500 * time.Millisecond, 15 * time.Second},
	{27 * time.Second, 30 * time.Second},
	{54 * time.Second, 60 * time.Second},
	{108 * time.Second, 120 * time.Second},
	{216 * time.Second, 240 * time.Second},
	{270 * time.Second, 300 * time.Second},
}

func Select(request TimedRequest, previous *Decision, launch, observed, enclosing time.Time, draw func(int64) int64) (Decision, error) {
	if launch.IsZero() || request.FailedAt.Before(launch) || request.FailedAt.After(observed) {
		return Decision{}, errors.New("timed extension EAGAIN failed_at is outside the process attempt")
	}
	cutoff := request.FailedAt.Add(6 * time.Hour)
	count, step := uint64(1), 0
	if previous != nil {
		cutoff = previous.RetryBefore
		count = previous.Count + 1
		if request.FailedAt.Sub(launch) <= 300*time.Second {
			step = min(previous.Step+1, len(jitterBands)-1)
		}
	}
	if request.RetryBefore.Before(cutoff) {
		cutoff = request.RetryBefore
	}
	if !enclosing.IsZero() && enclosing.Before(cutoff) {
		cutoff = enclosing
	}
	decision := Decision{TimedResume: TimedResume{Version: TimedVersion, Mode: request.Mode, Count: count, RetryBefore: cutoff.UTC(), CheckpointID: request.CheckpointID}, Step: step, FailedAt: request.FailedAt.UTC()}
	band := jitterBands[step]
	lower, upper := request.FailedAt.Add(band.min), request.FailedAt.Add(band.max)
	if floor := request.NotBefore; floor != nil && floor.After(lower) {
		lower = *floor
		if floor.After(upper) {
			upper = floor.Add(band.max - band.min)
			capAt := request.FailedAt.Add(300 * time.Second)
			if !floor.After(capAt) && upper.After(capAt) {
				upper = capAt
			}
		}
	}
	if !upper.Before(cutoff) {
		upper = cutoff.Add(-time.Nanosecond)
	}
	if !upper.Before(lower) {
		decision.EligibleAt = lower.Add(time.Duration(draw(int64(upper.Sub(lower)) + 1))).UTC()
	}
	return decision, nil
}

const ExpiredMessage = "[provider_retry_exhausted] The retry window expired before Codex could restart."

type AdmissionExpired struct{ Decision Decision }

func (*AdmissionExpired) Error() string { return ExpiredMessage }

func (expired *AdmissionExpired) FailureAttributes() map[string]any {
	return map[string]any{"code": "provider_retry_exhausted", "stage": "retry_admission", "retry_count": expired.Decision.Count, "retry_before": expired.Decision.RetryBefore}
}

type TimedLaunch struct {
	Resume    *TimedResume
	Admit     func(context.Context) error
	StartedAt time.Time
}

type timedLaunchKey struct{}

func WithTimedLaunch(ctx context.Context, launch *TimedLaunch) context.Context {
	return context.WithValue(ctx, timedLaunchKey{}, launch)
}

func LaunchFrom(ctx context.Context) *TimedLaunch {
	launch, _ := ctx.Value(timedLaunchKey{}).(*TimedLaunch)
	return launch
}
