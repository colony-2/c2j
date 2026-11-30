package extensioneagain

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExtensionEAGAINTimedDecode(t *testing.T) {
	const dates = `,"failed_at":"2026-11-27T00:00:00.123Z","retry_before":"2026-11-27T06:00:00+00:00"`
	const abandon = `{"eagain":{"version":2,"mode":"abandon"` + dates
	const persist = `{"eagain":{"version":2,"mode":"persist"` + dates
	digest := strings.Repeat("ab", 32)
	valid := []string{
		abandon + `}}`,
		abandon + `,"not_before":"2026-11-27T00:05:00Z"}}`,
		persist + `,"next_inputs":{"x":9007199254740993,"y":null},"checkpoint_id":"` + digest + `"}}`,
	}
	for _, wire := range valid {
		_, err := DecodeTimed([]byte(wire), len(wire))
		require.NoError(t, err, wire)
		_, err = DecodeTimed([]byte(wire), len(wire)-1)
		require.Error(t, err)
		_, err = Decode([]byte(wire), len(wire))
		require.Error(t, err)
	}
	for _, wire := range []string{
		`{"eagain":{"version":1,"mode":"abandon"}}`,
		`{"eagain":{"version":2,"mode":"abandon"}}`,
		abandon + `}} {}`,
		abandon + `},"other":true}`,
		abandon + `,"version":2}}`,
		abandon + `,"not_before":null}}`,
		abandon + `,"not_before":"2026-11-27T00:05:00+24:00"}}`,
		abandon + `,"not_before":"2026-11-27T00:05:00,123Z"}}`,
		abandon + `,"next_inputs":{}}}`,
		abandon + `,"checkpoint_id":""}}`,
		persist + `,"next_inputs":{}}}`,
		persist + `,"next_inputs":null,"checkpoint_id":"` + digest + `"}}`,
		persist + `,"next_inputs":[],"checkpoint_id":"` + digest + `"}}`,
		persist + `,"next_inputs":{},"checkpoint_id":"sha256:` + digest + `"}}`,
		persist + `,"next_inputs":{"nested":{"x":true,"x":false}},"checkpoint_id":"` + digest + `"}}`,
	} {
		_, err := DecodeTimed([]byte(wire), len(wire))
		require.Error(t, err, wire)
	}
}

func TestExtensionEAGAINTimedPacing(t *testing.T) {
	failed := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	request := TimedRequest{Version: 2, Mode: Abandon, FailedAt: failed, RetryBefore: failed.Add(12 * time.Hour)}
	minimum := func(int64) int64 { return 0 }
	maximum := func(width int64) int64 { return width - 1 }
	previous, err := Select(request, nil, failed, failed, time.Time{}, minimum)
	require.NoError(t, err)
	require.Equal(t, failed.Add(6*time.Hour), previous.RetryBefore)
	for _, test := range []struct {
		name    string
		attempt time.Duration
		step    int
	}{
		{"below", 300*time.Second - time.Nanosecond, 1},
		{"at", 300 * time.Second, 1},
		{"above", 300*time.Second + time.Nanosecond, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			followup := request
			launch := failed.Add(time.Hour)
			followup.Mode = Persist
			followup.CheckpointID = strings.Repeat("0", 64)
			followup.FailedAt = launch.Add(test.attempt)
			got, err := Select(followup, &previous, launch, followup.FailedAt.Add(time.Minute), time.Time{}, minimum)
			require.NoError(t, err)
			require.Equal(t, test.step, got.Step)
			require.Equal(t, uint64(2), got.Count)
			require.Equal(t, previous.RetryBefore, got.RetryBefore)
			require.Equal(t, followup.CheckpointID, got.CheckpointID)
		})
	}
	for generation := 0; generation < 12; generation++ {
		var high, low Decision
		var prior *Decision
		if generation != 0 {
			prior = &previous
		}
		low, err = Select(request, prior, failed, failed, time.Time{}, minimum)
		require.NoError(t, err)
		high, err = Select(request, prior, failed, failed, time.Time{}, maximum)
		require.NoError(t, err)
		step := min(generation, 5)
		require.Equal(t, step, low.Step)
		require.Equal(t, uint64(generation+1), low.Count)
		require.Equal(t, failed.Add(jitterBands[step].min), low.EligibleAt)
		require.Equal(t, failed.Add(jitterBands[step].max), high.EligibleAt)
		previous = low
	}
	for _, test := range []struct {
		name             string
		floor, low, high time.Duration
	}{
		{"in_band", 14 * time.Second, 14 * time.Second, 15 * time.Second},
		{"overtakes_band", 16 * time.Second, 16 * time.Second, 17500 * time.Millisecond},
		{"below_cap", 299 * time.Second, 299 * time.Second, 300 * time.Second},
		{"at_cap", 300 * time.Second, 300 * time.Second, 300 * time.Second},
		{"above_cap", 420 * time.Second, 420 * time.Second, 421500 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			floor := failed.Add(test.floor)
			request.NotBefore = &floor
			for _, sample := range []struct {
				pick  func(int64) int64
				delay time.Duration
			}{{minimum, test.low}, {maximum, test.high}} {
				got, err := Select(request, nil, failed, failed, time.Time{}, sample.pick)
				require.NoError(t, err)
				require.Equal(t, failed.Add(sample.delay), got.EligibleAt)
			}
			got, err := Select(request, nil, failed, failed, floor, maximum)
			require.NoError(t, err)
			require.True(t, got.EligibleAt.IsZero())
			require.Equal(t, floor, got.RetryBefore)
		})
	}
}
