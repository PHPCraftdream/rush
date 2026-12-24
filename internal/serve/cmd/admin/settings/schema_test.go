package settingsctl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

type schemaShape struct {
	Defs map[string]struct {
		Properties map[string]struct {
			Description string `json:"description"`
			Enum        []any  `json:"enum"`
		} `json:"properties"`
	} `json:"$defs"`
}

// facts flattens a schema into sorted definition/property/description/enum
// lines; key order and enum order do not matter.
func (s schemaShape) facts() []string {
	var out []string
	for def, d := range s.Defs {
		out = append(out, def)
		for name, prop := range d.Properties {
			enum := make([]string, 0, len(prop.Enum))
			for _, v := range prop.Enum {
				enum = append(enum, fmt.Sprint(v))
			}
			slices.Sort(enum)
			out = append(out, fmt.Sprintf("%s.%s %q %v", def, name, prop.Description, enum))
		}
	}
	slices.Sort(out)
	return out
}

// Revert-check: removing StoreOptions from schema.json (or editing any config
// jsonschema tag without regenerating it).
func TestCommittedSchemaIsFresh(t *testing.T) {
	committedBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "schema.json"))
	require.NoError(t, err)
	generatedBytes, err := json.Marshal(configSchema())
	require.NoError(t, err)

	var committed, generated schemaShape
	require.NoError(t, json.Unmarshal(committedBytes, &committed))
	require.NoError(t, json.Unmarshal(generatedBytes, &generated))
	require.Equal(t, generated.facts(), committed.facts(),
		"schema.json is stale: regenerate it with `go run . schema`")
}
