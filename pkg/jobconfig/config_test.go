package jobconfig

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/colony-2/c2j/pkg/configuration"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func TestJobConfigOverlayAndRemoval(t *testing.T) {
	ctx := t.Context()
	state := new(State)
	set, err := Parse(`{"color":"job","null":null,"false":false,"zero":0,"empty":""}`)
	require.NoError(t, err)
	state.Apply(Change{Set: set})
	base := jobdb.ConfigurationSnapshot{Revision: "base", Values: map[string]json.RawMessage{"color": json.RawMessage(`"cell"`), "other": json.RawMessage(`"tenant"`)}}
	fetch := func(context.Context) (jobdb.ConfigurationSnapshot, error) { return base, nil }
	first := state.Snapshot()
	state.Apply(Change{Remove: []string{"color"}})
	input := map[string]any{"color": configuration.Ref("color"), "other": configuration.Ref("other"), "null": configuration.Ref("null"), "zero": configuration.Ref("zero"), "false": configuration.Ref("false"), "empty": configuration.Ref("empty")}
	resolved, diagnostics, err := configuration.MaterializeInput(ctx, nil, input, first.Overlay(fetch))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"color": "job", "other": "tenant", "null": nil, "zero": float64(0), "false": false, "empty": ""}, resolved)
	require.Equal(t, "base", diagnostics.Revision)
	current, err := state.Snapshot().Overlay(fetch)(ctx)
	require.NoError(t, err)
	require.Equal(t, base.Values["color"], current.Values["color"])
	require.Len(t, base.Values, 2, "overlay must not mutate provider state")
	providerFailure := errors.New("base unavailable")
	_, err = first.Overlay(func(context.Context) (jobdb.ConfigurationSnapshot, error) {
		return jobdb.ConfigurationSnapshot{}, providerFailure
	})(ctx)
	require.ErrorIs(t, err, providerFailure)
}

func TestJobConfigRejectsReservedValues(t *testing.T) {
	for _, raw := range []string{`null`, `[]`, `{"_c2j_execution_bases": {}}`, `{"permissions.submit":true}`, `{"val":{"$c2j_ref":{"kind":"config","name":"other"}}}`} {
		t.Run(raw, func(t *testing.T) {
			_, err := Parse(raw)
			require.Error(t, err)
		})
	}
	require.Error(t, (Change{Set: Values{"name": json.RawMessage(`null`)}, Remove: []string{"name"}}).Validate())
	require.Error(t, (Change{Remove: []string{"name", "name"}}).Validate())
}
