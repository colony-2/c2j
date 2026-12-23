package executionruntime

import (
	"encoding/json"
	"strings"
	"testing"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/jobdb/pkg/jobdb/clientpayload"
	"github.com/stretchr/testify/require"
)

func TestPackageAdviceUsesFinalDemandAndFitsPayload(t *testing.T) {
	demand := execution.Demand{SchemaVersion: execution.DemandSchemaVersion, RecipeResolution: "resolved", Effective: execution.Requirements{Base: str("ubuntu-arm64")}}
	raw, err := execution.PayloadWithDemand(json.RawMessage(`{"wide":9007199254740993,"c2j":{"package_advice":"stale"}}`), demand)
	require.NoError(t, err)
	block := &packages.Block{Refs: []string{"uv:ruff", "uv:ruff"}}
	matching := &stagedPackageAdvice{selector: "ubuntu*", block: block}
	updated, changed := composePackageAdvice(t.Context(), raw, matching)
	require.True(t, changed)
	require.JSONEq(t, `{"refs":["uv:ruff","uv:ruff"]}`, string(readPackageAdvice(t, updated)))
	unchanged, changed := composePackageAdvice(t.Context(), updated, matching)
	require.False(t, changed)
	require.Equal(t, updated, unchanged)
	for _, advice := range []*stagedPackageAdvice{
		{selector: "macos*", block: block},
		{selector: "ubuntu*", block: &packages.Block{Refs: []string{"uv:" + strings.Repeat("x", clientpayload.MaxBytes)}}},
	} {
		updated, changed := composePackageAdvice(t.Context(), raw, advice)
		require.True(t, changed)
		require.Nil(t, readPackageAdvice(t, updated))
		required, err := execution.PayloadDemand(updated)
		require.NoError(t, err)
		require.Equal(t, demand, *required)
		require.Contains(t, string(updated), `"wide":9007199254740993`)
	}
}
