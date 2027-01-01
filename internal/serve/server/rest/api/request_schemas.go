package api

import (
	"reflect"
	"slices"
	"strings"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
)

// BatchTrustedAgentDepth is the largest max_agent_depth a served batch may ask for.
const BatchTrustedAgentDepth = 2

// The members of agent.BatchExternalSpec by the place that takes them; the
// server refuses a member anywhere else.
var (
	batchCLIOnlyMembers = []string{"inputs", "outputs", "exports_answer", "resumable"}
	batchGroupMembers   = []string{"mode", "on_fail", "notify", "max_parallel", "items"}
	batchLeafMembers    = []string{"tool", "input", "id", "needs", "if", "continue_on_error", "timeout", "matrix", "matrix_bind"}
)

type APIBatchTaskRequest struct {
	Role            agent.RequestedModelRole `json:"role,omitempty"`
	Prompt          string                   `json:"prompt"`
	ResumeSessionID string                   `json:"resume_session_id,omitempty"`
	TimeoutSeconds  int                      `json:"timeout_seconds,omitempty"`
	MaxAgentDepth   *int                     `json:"max_agent_depth,omitempty"`
}
type (
	APIBatchAnswerRequest struct {
		Text string `json:"text"`
	}
	APIBatchExactAnswerRequest struct {
		Token         string `json:"token"`
		Sequence      string `json:"sequence"`
		RouteRevision string `json:"route_revision"`
		Text          string `json:"text"`
	}
)

type APISessionTitleRequest struct {
	Title string `json:"title,omitempty"`
}

func openAPIRequestSchemas() map[string]any {
	str, integer := map[string]any{"type": "string"}, map[string]any{"type": "integer"}
	object := func(props map[string]any, required ...string) map[string]any {
		s := map[string]any{"type": "object", "properties": props}
		if len(required) > 0 {
			s["required"] = required
		}
		return s
	}
	dto := func(value any, excluded map[string]bool, overrides map[string]any) map[string]any {
		t := reflect.TypeOf(value)
		props := map[string]any{}
		var required []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := f.Tag.Get("json")
			name := strings.Split(tag, ",")[0]
			if name == "" || name == "-" || excluded[name] {
				continue
			}
			schema := overrides[name]
			if schema == nil {
				fieldType := f.Type
				for fieldType.Kind() == reflect.Pointer {
					fieldType = fieldType.Elem()
				}
				switch fieldType.Kind() {
				case reflect.String:
					schema = str
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					schema = integer
				case reflect.Bool:
					schema = map[string]any{"type": "boolean"}
				case reflect.Slice:
					schema = map[string]any{"type": "array"}
				default:
					schema = map[string]any{}
				}
			}
			props[name] = schema
			if !strings.Contains(tag, "omitempty") {
				required = append(required, name)
			}
		}
		return object(props, required...)
	}
	ref := func(name string) map[string]any { return map[string]any{"$ref": "#/components/schemas/" + name} }
	enum := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	anyObject := map[string]any{"type": "object"}
	depth := map[string]any{"type": "integer", "minimum": 0, "maximum": BatchTrustedAgentDepth}
	batchMembers := map[string]any{
		"mode": enum("parallel", "sequential"), "on_fail": enum("stop", "continue"), "notify": enum("all", "each"),
		"max_parallel": map[string]any{"type": "integer", "minimum": 0}, "max_agent_depth": depth,
		"items": map[string]any{"type": "array", "items": ref("BatchItemSpec")}, "needs": map[string]any{"type": "array", "items": str, "minItems": 1},
		"input": map[string]any{}, "env": anyObject, "matrix": anyObject, "matrix_bind": anyObject,
	}
	batch := func(required []string, excluded ...[]string) map[string]any {
		without := map[string]bool{}
		for _, name := range slices.Concat(append(excluded, batchCLIOnlyMembers)...) {
			without[name] = true
		}
		schema := dto(agent.BatchExternalSpec{}, without, batchMembers)
		delete(schema, "required")
		if len(required) > 0 {
			schema["required"] = required
		}
		schema["additionalProperties"] = false
		return schema
	}
	return map[string]any{
		"Problem":                 dto(apiauth.APIProblem{}, nil, nil),
		"RunCreateRequest":        dto(apiRunCreateRequest{}, nil, nil),
		"RunInjectRequest":        dto(apiRunInjectRequest{}, nil, nil),
		"SessionTitleRequest":     dto(APISessionTitleRequest{}, nil, nil),
		"PermissionAnswerRequest": dto(apiPermissionAnswer{}, nil, map[string]any{"decision": enum("allow", "deny")}),
		"TaskCreateRequest":       dto(APIBatchTaskRequest{}, nil, map[string]any{"timeout_seconds": map[string]any{"type": "integer", "minimum": 0}, "max_agent_depth": depth}),
		"BatchAnswerRequest":      dto(APIBatchAnswerRequest{}, nil, nil),
		"BatchExactAnswerRequest": dto(APIBatchExactAnswerRequest{}, nil, nil),
		"BatchItemsFragment":      map[string]any{"type": "array", "minItems": 1, "items": ref("BatchItemSpec")},
		"BatchItemSpec":           map[string]any{"oneOf": []any{ref("BatchNestedSpec"), ref("BatchTaskSpec")}},
		"BatchCreateRequest":      batch(nil, batchLeafMembers),
		"BatchNestedSpec":         batch(nil, batchLeafMembers, []string{"env"}),
		"BatchTaskSpec":           batch([]string{"tool"}, batchGroupMembers),
	}
}
