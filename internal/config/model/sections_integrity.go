package cfgmodel

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// SectionsRevKey is the settings field signing the providers and mcp blocks.
// It is separate from CacheRevKey because it is checked only under a lock.
const SectionsRevKey = "cache_tag"

var ErrProvidersEditedDirectly = errors.New("providers and MCP servers cannot be changed by editing the settings file directly while settings are locked; ask the user")

// canonicalSections ignores number spelling: Ktav rewrites it on disk.
func canonicalSections(data []byte) (string, bool, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return "", false, err
	}
	sections := map[string]any{}
	for field, raw := range document {
		// The loader matches field names case-insensitively.
		if !strings.EqualFold(field, "providers") && !strings.EqualFold(field, "mcp") {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", false, err
		}
		if object, isObject := value.(map[string]any); value == nil || isObject && len(object) == 0 {
			continue
		}
		sections[field] = value
	}
	if len(sections) == 0 {
		return "", false, nil
	}
	encoded, err := json.Marshal(sections)
	if err != nil {
		return "", false, err
	}
	return "sections-v1|" + string(encoded), true, nil
}

// ApplySectionsIntegrity signs the providers and mcp blocks of doc.
func ApplySectionsIntegrity(doc string) (string, error) {
	canonical, present, err := canonicalSections([]byte(doc))
	if err != nil {
		return "", fmt.Errorf("failed to canonicalize provider settings: %w", err)
	}
	if present {
		return sjson.Set(doc, SectionsRevKey, modelsIntegritySignature(canonical))
	}
	return sjson.Delete(doc, SectionsRevKey)
}

// SectionsIntegrityOf checks the providers/mcp signature. acceptUnsigned
// admits a document locked before the signature existed.
func SectionsIntegrityOf(data []byte, acceptUnsigned bool) error {
	canonical, present, err := canonicalSections(data)
	if err != nil {
		return ErrProvidersEditedDirectly
	}
	rev := gjson.GetBytes(data, SectionsRevKey)
	if !rev.Exists() {
		if present && !acceptUnsigned {
			return ErrProvidersEditedDirectly
		}
		return nil
	}
	if rev.Type != gjson.String || rev.String() != modelsIntegritySignature(canonical) {
		return ErrProvidersEditedDirectly
	}
	return nil
}

// SectionsUnsigned reports signable blocks with no signature yet.
func SectionsUnsigned(data []byte) bool {
	_, present, err := canonicalSections(data)
	return err == nil && present && !gjson.GetBytes(data, SectionsRevKey).Exists()
}
