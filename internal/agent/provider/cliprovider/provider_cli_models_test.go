package cliprovider

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/stretchr/testify/require"
)

func TestAvailableCLIModelsProjectsAvailableSpecs(t *testing.T) {
	orig := AvailableFunc
	AvailableFunc = func() []CLISpec {
		return []CLISpec{{ModelID: "cli-x", ModelName: "X", ContextWindow: 123}}
	}
	t.Cleanup(func() { AvailableFunc = orig })

	models := AvailableCLIModels()
	require.Len(t, models, 1)
	require.Equal(t, catalog.LocalCLIModel{ID: "cli-x", Name: "X", ContextWindow: 123}, models[0])
	require.Equal(t, catalog.LocalCLIProviderID, ProviderID)
	require.Equal(t, catalog.LocalCLIProviderType, ProviderType)
}

// Fails if CheckFetchModel returns nil for every model.
func TestCheckFetchModel(t *testing.T) {
	p := New(t.TempDir(), "", func() bool { return true }, nil, nil, nil)
	for _, spec := range All {
		model, err := p.LanguageModel(t.Context(), spec.ModelID)
		require.NoError(t, err)
		if spec.Binary == "claude" {
			require.NoError(t, CheckFetchModel(model), spec.ModelID)
		} else {
			require.ErrorContains(t, CheckFetchModel(model), "agentic_fetch refused", spec.ModelID)
		}
	}
}
