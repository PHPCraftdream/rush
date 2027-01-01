package toolcore

import (
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// MaxInlinedRefs bounds the expansion of references that fan out.
const MaxInlinedRefs = 500

// InlineSchemaRefs replaces local $ref with their targets: only properties
// reach the provider, so $defs would be lost. The server schema is not changed.
func InlineSchemaRefs(props, root map[string]any) map[string]any {
	in := &refInliner{root: root, open: make(map[string]bool), budget: MaxInlinedRefs}
	return in.named(props)
}

type refInliner struct {
	root   map[string]any
	open   map[string]bool
	budget int
}

// named walks a map whose keys are names, not schema keywords.
func (in *refInliner) named(schemas map[string]any) map[string]any {
	out := make(map[string]any, len(schemas))
	// Sorted: the budget must run out at the same place every time.
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		out[name] = in.schema(schemas[name])
	}
	return out
}

func (in *refInliner) schema(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = in.schema(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		ref, isRef := v["$ref"].(string)
		isRef = isRef && isLocalPointer(ref)
		var target map[string]any
		var known bool
		if isRef {
			target, known = in.target(ref)
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := v[key]
			switch key {
			case "$ref":
				if !isRef {
					out[key] = item
				}
			case "$defs", "definitions":
			case "default", "const", "enum", "examples":
				out[key] = item
			case "properties", "patternProperties":
				if named, ok := item.(map[string]any); ok {
					out[key] = in.named(named)
				} else {
					out[key] = item
				}
			default:
				out[key] = in.schema(item)
			}
		}
		if !isRef {
			return out
		}
		if !known {
			if _, typed := out["type"]; !typed {
				out["type"] = "object"
			}
			return out
		}
		if len(out) == 0 {
			return target
		}
		for key := range out {
			if !mergesFlat(key, target) {
				allOf, _ := out["allOf"].([]any)
				out["allOf"] = append([]any{target}, allOf...)
				return out
			}
		}
		maps.Copy(target, out)
		return target
	default:
		return value
	}
}

// mergesFlat reports whether a keyword next to a $ref can stand in one object
// with the target: an annotation, or a self-contained assertion the target lacks.
func mergesFlat(key string, target map[string]any) bool {
	switch key {
	case "$comment", "$id", "$schema", "$anchor", "$dynamicAnchor", "$vocabulary",
		"title", "description", "default", "deprecated", "readOnly", "writeOnly", "examples",
		"contentEncoding", "contentMediaType", "contentSchema":
		return true
	case "type", "enum", "const", "format", "pattern", "minLength", "maxLength", "multipleOf",
		"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "minItems", "maxItems",
		"uniqueItems", "minProperties", "maxProperties", "required", "nullable":
		_, collision := target[key]
		return !collision
	default:
		return strings.HasPrefix(key, "x-")
	}
}

// target expands one reference. A recursive or over-budget one keeps only its
// kind. ok is false for a reference to nothing.
func (in *refInliner) target(ref string) (schema map[string]any, ok bool) {
	node, ok := in.lookup(ref)
	if !ok {
		return nil, false
	}
	definition, isObject := node.(map[string]any)
	if !isObject || in.open[ref] || in.budget <= 0 {
		return in.kind(node), true
	}
	in.budget--
	in.open[ref] = true
	defer delete(in.open, ref)
	schema, _ = in.schema(definition).(map[string]any)
	return schema, true
}

func isLocalPointer(ref string) bool {
	if !strings.HasPrefix(ref, "#") {
		return false
	}
	return strings.HasPrefix(ref, "#/") || (len(ref) >= 4 && strings.EqualFold(ref[1:4], "%2F"))
}

// lookup follows a local JSON pointer to a schema.
func (in *refInliner) lookup(ref string) (any, bool) {
	if !strings.HasPrefix(ref, "#") {
		return nil, false
	}
	pointer, err := url.PathUnescape(ref[1:])
	if err != nil || !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	var node any = in.root
	for _, part := range strings.Split(pointer[1:], "/") {
		switch parent := node.(type) {
		case map[string]any:
			node = parent[strings.NewReplacer("~1", "/", "~0", "~").Replace(part)]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(parent) {
				return nil, false
			}
			node = parent[i]
		default:
			return nil, false
		}
	}
	return node, node != nil
}

// maxRefAliases bounds a chain of references that only name each other.
const maxRefAliases = 32

// kind describes a target without expanding it. It never refuses a value the
// target accepts: an unknown kind accepts anything.
func (in *refInliner) kind(node any) map[string]any {
	for range maxRefAliases {
		if accepts, ok := node.(bool); ok && !accepts {
			return map[string]any{"not": map[string]any{}}
		}
		definition, ok := node.(map[string]any)
		if !ok {
			break
		}
		if typ, ok := definition["type"]; ok {
			out := map[string]any{"type": typ}
			if list, _ := typ.([]any); typ == "array" || slices.Contains(list, any("array")) {
				out["items"] = map[string]any{}
			}
			return out
		}
		ref, _ := definition["$ref"].(string)
		if node, ok = in.lookup(ref); !ok {
			break
		}
	}
	return map[string]any{}
}
