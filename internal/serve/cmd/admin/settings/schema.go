package settingsctl

import (
	"encoding/json"
	"fmt"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/agent/provider/hyper"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/providers/discover"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/invopop/jsonschema"
	"github.com/spf13/cobra"
)

var schemaCmd = &cobra.Command{
	Use:    "schema",
	Args:   cobra.NoArgs,
	Short:  "Generate JSON schema for configuration",
	Long:   "Generate JSON schema for the rush configuration file",
	Hidden: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		bts, err := json.MarshalIndent(configSchema(), "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal schema: %w", err)
		}
		fmt.Println(string(bts))
		return nil
	},
}

// configSchema builds what `rush schema` prints and schema.json commits.
func configSchema() *jsonschema.Schema {
	schema := new(jsonschema.Reflector).Reflect(&config.Config{})
	setProviderTypeEnum(schema)
	return schema
}

// setProviderTypeEnum overwrites the provider `type` enum with the live set
// of accepted values rather than a hand-maintained struct tag. The values
// must match provider types accepted by config loading: Catwalk types, Rush's
// Hyper and Codex subscription providers, and custom types registered by
// enrichers (e.g. ollama, omlx, litellm, lmstudio). Sourcing the enum keeps
// the published schema from drifting as provider types are added or renamed.
func setProviderTypeEnum(schema *jsonschema.Schema) {
	def, ok := schema.Definitions["ProviderConfig"]
	if !ok || def.Properties == nil {
		return
	}
	typeProp, ok := def.Properties.Get("type")
	if !ok {
		return
	}

	var types []string
	for _, t := range catwalk.KnownProviderTypes() {
		types = append(types, string(t))
	}
	types = append(types, string(hyper.Name))
	// Codex subscription auth is Rush-native rather than a Catwalk provider.
	types = append(types, "openai-codex")
	types = append(types, discover.RegisteredProviderTypes()...)

	typeProp.Enum = make([]any, len(types))
	for i, t := range types {
		typeProp.Enum[i] = t
	}
}

// NewSchemaCmd returns the rush schemaCmd command (former root.go registration; lane K2 of
// the sprint0 cmd split replaced rootCmd.AddCommand with constructors).
func NewSchemaCmd() *cobra.Command {
	return cmdkit.DeepFreshCmd(schemaCmd)
}
