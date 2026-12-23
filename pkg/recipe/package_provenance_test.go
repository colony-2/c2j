package recipe

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPackageLiteralProvenanceRoundTrip(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		execution  string
		refs       []string
		wantPython bool
	}{
		{name: "no execution"},
		{name: "base only", execution: "execution: {base: linux}\n"},
		{name: "empty package list", execution: "execution: {packages: []}\n"},
		{name: "ordered repeats", execution: "execution: {packages: ['uv:ruff', 'uv:uvicorn', 'uv:ruff']}\n", refs: []string{"uv:ruff", "uv:uvicorn", "uv:ruff"}},
		{name: "empty Python only", execution: "execution: {python: {}}\n", wantPython: true},
		{name: "root merge", execution: "<<: {execution: {packages: ['uv:ruff', 'uv:ruff'], python: {}}}\n", refs: []string{"uv:ruff", "uv:ruff"}, wantPython: true},
		{name: "root merge alias", execution: "defaults: &defaults {execution: {packages: ['uv:ruff', 'uv:ruff']}}\n<<: *defaults\n", refs: []string{"uv:ruff", "uv:ruff"}},
		{name: "merge sequence precedence", execution: "<<: [{execution: {packages: ['uv:ruff', 'uv:ruff']}}, {execution: {packages: ['uv:wrong'], python: {}}}]\n", refs: []string{"uv:ruff", "uv:ruff"}},
		{name: "local execution before merge", execution: "execution: {python: {}}\n<<: {execution: {packages: ['uv:wrong']}}\n", wantPython: true},
		{name: "local execution after merge", execution: "<<: {execution: {packages: ['uv:wrong']}}\nexecution: {python: {}}\n", wantPython: true},
		{name: "local null suppresses merged execution", execution: "<<: {execution: {packages: ['uv:wrong']}}\nexecution: null\n"},
		{name: "nested root merge", execution: "<<: {<<: {execution: {packages: ['uv:wrong']}}, execution: {python: {}}}\n", wantPython: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			source := []byte("id: provenance\n" + scenario.execution + "sequence: []\n")
			authored, err := LoadRecipeFromString(source)
			require.NoError(t, err)
			wantLiteral := len(scenario.refs) > 0 || scenario.wantPython
			require.Equal(t, wantLiteral, authored.literalPackageSource)
			snapshot, err := yaml.Marshal(authored)
			require.NoError(t, err)
			loaded, err := LoadInternalRecipeFromString(snapshot)
			require.NoError(t, err)
			require.Equal(t, authored, loaded)
			legacy, err := LoadInternalRecipeFromString(source)
			require.NoError(t, err)
			require.False(t, legacy.literalPackageSource)
			require.Nil(t, legacy.LiteralPackages())
			if !wantLiteral {
				require.NotContains(t, string(snapshot), literalPackageSourceComment)
				require.Nil(t, loaded.LiteralPackages())
				return
			}
			require.Contains(t, string(snapshot), literalPackageSourceComment)
			literal := loaded.LiteralPackages()
			require.NotNil(t, literal)
			require.Equal(t, scenario.refs, literal.Packages)
			if scenario.wantPython {
				require.NotNil(t, literal.Python)
				require.Empty(t, literal.Python.Dependencies)
			} else {
				require.Nil(t, literal.Python)
			}
		})
	}
}

func TestPackageLiteralProvenanceIgnoresStrayMarker(t *testing.T) {
	loaded, err := LoadInternalRecipeFromString([]byte("id: empty\n" + literalPackageSourceComment + "\nexecution: {base: linux}\nsequence: []\n"))
	require.NoError(t, err)
	require.False(t, loaded.literalPackageSource)
	require.Nil(t, loaded.LiteralPackages())
}
