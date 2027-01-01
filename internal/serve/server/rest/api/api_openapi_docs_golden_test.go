package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/store/db"
)

var updateOpenAPIDocs = flag.Bool("update-openapi-docs", false, "rewrite docs/api/openapi.json from the served document")

// servedOpenAPIDocument is exactly what GET /api/v1/openapi.json serializes.
func servedOpenAPIDocument(t *testing.T) any {
	t.Helper()
	raw, err := json.Marshal(BuildOpenAPIDocument(APIRoutes()))
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	return normalizeOpenAPIVersion(decoded)
}

// normalizeOpenAPIVersion replaces info.version, which embeds the build timestamp.
func normalizeOpenAPIVersion(document any) any {
	if root, ok := document.(map[string]any); ok {
		if info, ok := root["info"].(map[string]any); ok {
			info["version"] = "build-version"
		}
	}
	return document
}

// Breaking change: explicit reviewer requests over the output cap are rejected before run creation.
func TestAPIRunReviewerOutputLimitAdmission(t *testing.T) {
	application := newOpenAPITestApp(t)
	const reviewerModel = "reviewer-cap-fixture"
	application.Store().Config().Providers.Set("openaicompat", config.ProviderConfig{
		ID: "openaicompat", Type: openaicompat.Name, BaseURL: "http://127.0.0.1", APIKey: "fixture",
		Models: []catwalk.Model{{ID: reviewerModel, Name: "Reviewer", DefaultMaxTokens: 1024}},
	})
	cfg := application.Store().Config()
	if cfg.Models == nil {
		cfg.Models = make(map[config.SelectedModelType]config.SelectedModel)
	}
	cfg.Models[config.SelectedModelTypeReviewer] = config.SelectedModel{Provider: "openaicompat", Model: reviewerModel, MaxTokens: 2048}
	registry := NewAPIRunRegistry(nil)
	backend := NewAPIRunBackendWithPolicy(application, nil, false)
	routes := apiRunWriteRoutesWithRegistry(APIAppWriteStore{App: application}, backend, registry)
	handler := NewAPIHandler(routes)
	path := ApiBasePath + "/sessions/missing-session/runs"

	response := serveOpenAPIRequest(t, handler, http.MethodPost, path, `{"prompt":"review","role":"reviewer"}`, "run")
	if response.Code != http.StatusBadRequest || response.Header().Get("Content-Type") != "application/problem+json" || !strings.Contains(response.Body.String(), "reviewer_output_limit") {
		t.Fatalf("explicit reviewer create = %d %q %s, want 400 reviewer_output_limit problem", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
	if len(registry.Runs) != 0 {
		t.Fatalf("rejected reviewer request created %d registry entries", len(registry.Runs))
	}

	response = serveOpenAPIRequest(t, handler, http.MethodPost, path, `{"prompt":"review"}`, "run")
	if response.Code != http.StatusNotFound {
		t.Fatalf("smart create = %d, want 404 for missing session", response.Code)
	}

	cfg.Options.ReviewerAllowReducedOutput = true
	response = serveOpenAPIRequest(t, handler, http.MethodPost, path, `{"prompt":"review","role":"reviewer"}`, "run")
	if response.Code != http.StatusNotFound {
		t.Fatalf("opted-in reviewer create = %d, want 404 for missing session", response.Code)
	}
}

// Breaking change: an outdated snapshot hides served API contract changes.
func TestOpenAPIDocsSnapshotMatchesServedDocument(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "..", "docs", "api", "openapi.json")
	served := servedOpenAPIDocument(t)
	if *updateOpenAPIDocs {
		var data bytes.Buffer
		encoder := json.NewEncoder(&data)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(served); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot any
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	if !reflect.DeepEqual(normalizeOpenAPIVersion(snapshot), served) {
		t.Fatalf("%s differs from the served OpenAPI document; regenerate with -args -update-openapi-docs", path)
	}
}

// Breaking change: object schemas reject the array payloads returned by list handlers.
func TestOpenAPIListResponsesMatchPublishedArraySchemas(t *testing.T) {
	document := publishedOpenAPIDocumentFromHandler(t)
	application := newOpenAPITestApp(t)
	if providers := application.Store().Config().EnabledProviders(); len(providers) != 0 {
		t.Fatalf("test config has %d enabled providers, want none", len(providers))
	}
	handler := NewAPIHandler(APIRoutesWithDeps(apiAppReadStore{app: application}))
	assertPublishedArrayResponse(t, document, "/models", "listModels", nil, serveOpenAPIRequest(t, handler, http.MethodGet, ApiBasePath+"/models", "", "read"))
	application.Store().Config().Providers.Set("openaicompat", config.ProviderConfig{
		ID: "openaicompat", Type: openaicompat.Name, BaseURL: "http://127.0.0.1", APIKey: "fixture",
		Models: []catwalk.Model{{ID: "model-1", Name: "Model One"}},
	})
	assertPublishedArrayResponse(t, document, "/models", "listModels", []string{"id", "name", "provider"}, serveOpenAPIRequest(t, handler, http.MethodGet, ApiBasePath+"/models", "", "read"))

	broker := newOpenAPIPermissionBrokerForTest(t)
	permissionHandler := NewAPIHandler(APIPermissionRoutes(broker))
	permissionPath := ApiBasePath + "/permissions"
	assertPublishedArrayResponse(t, document, "/permissions", "listPermissions", nil, serveOpenAPIRequest(t, permissionHandler, http.MethodGet, permissionPath, "", "run"))
	broker.accept(permission.PermissionRequest{ID: "permission-1", SessionID: "session-1", ToolName: "read", Action: "inspect", Description: "inspect file"})
	assertPublishedArrayResponse(t, document, "/permissions", "listPermissions", []string{"id", "session_id", "run_id", "tool", "action", "description", "created_at"}, serveOpenAPIRequest(t, permissionHandler, http.MethodGet, permissionPath, "", "run"))
}

// Breaking change: omitting a real start failure's 503 schema breaks API clients.
func TestOpenAPIRunStartUnavailableMatchesPublishedProblemSchema(t *testing.T) {
	document := publishedOpenAPIDocumentFromHandler(t)
	application := newOpenAPITestApp(t)
	routes := apiRunRoutes()
	routes[0].Handler = APIRunCreateHandlerWithSnapshot(APIAppWriteStore{App: application}, NewAPIRunBackendWithPolicy(application, nil, false), NewAPIRunRegistry(nil), func() (*config.Config, error) {
		return nil, errors.New("fixture snapshot failure")
	})
	handler := NewAPIHandler(routes)
	response := serveOpenAPIRequest(t, handler, http.MethodPost, ApiBasePath+"/sessions/session-1/runs", `{"prompt":"start"}`, "run")
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("run start = %d %q, want 503 application/problem+json", response.Code, response.Header().Get("Content-Type"))
	}
	assertPublishedProblemResponse(t, document, "/sessions/{id}/runs", "createRun", response)
	assertPublishedProblemSchema(t, document, "/sessions", "post", "createSession")
	assertPublishedProblemSchema(t, document, "/sessions/{id}/fork", "post", "forkSession")
	assertPublishedProblemSchema(t, document, "/batches", "post", "createBatch")
	assertPublishedProblemSchema(t, document, "/batches/{root}", "get", "getBatch")
}

// Breaking change: incorrect published request-body refs or requiredness break API clients.
func TestOpenAPIRequestBodiesMatchPublishedRoutes(t *testing.T) {
	document := publishedOpenAPIDocumentFromHandler(t)
	servers, ok := document["servers"].([]any)
	if !ok || len(servers) != 1 {
		t.Fatalf("published servers = %#v, want one server", document["servers"])
	}
	server, ok := servers[0].(map[string]any)
	if !ok || server["url"] != ApiBasePath {
		t.Fatalf("published server = %#v, want base %q", servers[0], ApiBasePath)
	}
	schemas, ok := document["components"].(map[string]any)["schemas"].(map[string]any)
	if !ok {
		t.Fatalf("published component schemas missing: %#v", document["components"])
	}

	for _, route := range APIRoutes() {
		switch route.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
		default:
			continue
		}
		op := openAPIOperation(t, document, route.Pattern, LowercaseASCII(route.Method))
		requestBody, exists := op["requestBody"]
		if route.NoRequestBody {
			if exists {
				t.Errorf("%s %s unexpectedly publishes a request body", route.Method, route.Pattern)
			}
			continue
		}
		if !exists {
			t.Errorf("%s %s has no published request body", route.Method, route.Pattern)
			continue
		}
		body, ok := requestBody.(map[string]any)
		if !ok {
			t.Errorf("%s %s request body = %#v", route.Method, route.Pattern, requestBody)
			continue
		}
		bodyRequired, hasRequired := body["required"]
		if route.RequestBodyRequired {
			if bodyRequired != true {
				t.Errorf("%s %s request body required = %#v, want true", route.Method, route.Pattern, bodyRequired)
			}
		} else if hasRequired && bodyRequired != false {
			t.Errorf("%s %s optional request body required = %#v, want false or omitted", route.Method, route.Pattern, bodyRequired)
		}

		content, ok := body["content"].(map[string]any)
		if !ok {
			t.Errorf("%s %s request body content = %#v", route.Method, route.Pattern, body["content"])
			continue
		}
		mediaType, ok := content["application/json"].(map[string]any)
		if !ok {
			t.Errorf("%s %s application/json content missing", route.Method, route.Pattern)
			continue
		}
		requestSchema, ok := mediaType["schema"].(map[string]any)
		ref, refOK := requestSchema["$ref"].(string)
		const schemaPrefix = "#/components/schemas/"
		if !ok || !refOK || !strings.HasPrefix(ref, schemaPrefix) {
			t.Errorf("%s %s request schema ref = %#v", route.Method, route.Pattern, mediaType["schema"])
			continue
		}
		schemaName := strings.TrimPrefix(ref, schemaPrefix)
		if schemaName == "" || strings.Contains(schemaName, "/") {
			t.Errorf("%s %s request schema ref = %q", route.Method, route.Pattern, ref)
			continue
		}
		schema, ok := schemas[schemaName].(map[string]any)
		if !ok {
			t.Errorf("%s %s request schema %q does not resolve", route.Method, route.Pattern, ref)
			continue
		}
		if route.OperationID == "createRun" {
			required, _ := schema["required"].([]any)
			hasPrompt := false
			for _, name := range required {
				if name == "prompt" {
					hasPrompt = true
					break
				}
			}
			if !hasPrompt {
				t.Errorf("%s schema required = %#v, want prompt", ref, schema["required"])
			}
		}
	}
}

// Every member the batch parser takes at a place is published there, and no other.
// Breaks when a member moves between the batch*Members lists, or BatchTrustedAgentDepth is not the published maximum.
func TestOpenAPIBatchSchemasMatchTheServedParser(t *testing.T) {
	const leaf = `"tool":"view","input":{"file_path":"a"}`
	samples := map[string]string{
		"mode": `"mode":"sequential"`, "on_fail": `"mode":"sequential","on_fail":"stop"`, "notify": `"notify":"all"`,
		"max_parallel": `"max_parallel":1`, "max_agent_depth": `"max_agent_depth":2`, "items": `"items":[{` + leaf + `}]`,
		"tool": `"tool":"view"`, "input": `"input":{"file_path":"a"}`, "id": `"id":"a"`, "needs": `"needs":["b"]`,
		"if": `"if":"always()"`, "continue_on_error": `"continue_on_error":true`, "timeout": `"timeout":"45s"`,
		"exports_answer": `"exports_answer":true`, "resumable": `"resumable":true`, "env": `"env":{"KEY":"value"}`,
		"matrix":      `"id":"a","matrix":{"lines":[1,3]},"matrix_bind":{"limit":"matrix.lines"}`,
		"matrix_bind": `"id":"a","matrix":{"lines":[1,3]},"matrix_bind":{"limit":"matrix.lines"}`,
		"inputs":      `"inputs":{"kind":"text"}`, "outputs": `"outputs":{"kind":{"source":"resource_type","type":"string"}}`,
	}
	accepted := func(document string) bool {
		spec, err := agent.ParseBatchExternalSpecJSONWithAgentDepthAndLogic([]byte(document), BatchTrustedAgentDepth)
		return err == nil && spec.Batch != nil && !spec.Batch.Resumable // createBatchHandler refuses resumable
	}
	schemas := publishedOpenAPIDocumentFromHandler(t)["components"].(map[string]any)["schemas"].(map[string]any)
	places := map[string]struct{ base, before, after string }{
		"BatchCreateRequest": {`"items":[{` + leaf + `}]`, `{`, `}`},
		"BatchNestedSpec":    {`"items":[{` + leaf + `}]`, `{"items":[{`, `}]}`},
		"BatchTaskSpec":      {leaf, `{"items":[{`, `}]}`},
	}
	spec := reflect.TypeFor[agent.BatchExternalSpec]()
	for name, place := range places {
		published := schemas[name].(map[string]any)["properties"].(map[string]any)
		for i := range spec.NumField() {
			member, _, _ := strings.Cut(spec.Field(i).Tag.Get("json"), ",")
			if member == "" {
				continue
			}
			sample, known := samples[member]
			if !known {
				t.Fatalf("no sample for the batch member %q", member)
			}
			body := place.base
			if !strings.Contains(place.base, `"`+member+`":`) || name != "BatchTaskSpec" && (member == "tool" || member == "input") {
				body += "," + sample
			}
			if member == "env" && name == "BatchTaskSpec" {
				body += `,"if":"always()"` // only a predicate reads env
			}
			_, has := published[member]
			if got := accepted(place.before + body + place.after); got != has {
				t.Errorf("%s.%s: the server accepts it: %v, published: %v", name, member, got, has)
			}
		}
		depth := published["max_agent_depth"].(map[string]any)["maximum"]
		if depth != float64(BatchTrustedAgentDepth) || accepted(place.before+place.base+`,"max_agent_depth":3`+place.after) {
			t.Errorf("%s: published depth %v, the server takes at most %d", name, depth, BatchTrustedAgentDepth)
		}
	}
	if !accepted(places["BatchCreateRequest"].before+places["BatchCreateRequest"].base+`}`) || schemas["BatchCreateRequest"].(map[string]any)["required"] != nil {
		t.Error("a batch without a mode is parallel, so nothing is required")
	}
}

func newOpenAPIPermissionBrokerForTest(t *testing.T) *APIPermissionBroker {
	t.Helper()
	service := &openAPIPermissionService{events: make(chan pubsub.Event[permission.PermissionRequest], 1)}
	broker := NewAPIPermissionBroker(service, "", nil)
	broker.NewTimer = func(time.Duration) APIPermissionTimer { return openAPIPermissionTimer{ch: make(chan time.Time)} }
	if err := broker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := broker.Register("run-1", "session-1", "token"); err != nil {
		broker.Stop()
		t.Fatal(err)
	}
	t.Cleanup(broker.Stop)
	return broker
}

type openAPIPermissionService struct {
	permission.Service
	events chan pubsub.Event[permission.PermissionRequest]
}

func (s *openAPIPermissionService) Subscribe(context.Context) <-chan pubsub.Event[permission.PermissionRequest] {
	return s.events
}
func (*openAPIPermissionService) Deny(permission.PermissionRequest) {}

type openAPIPermissionTimer struct{ ch <-chan time.Time }

func (t openAPIPermissionTimer) C() <-chan time.Time { return t.ch }
func (openAPIPermissionTimer) Stop() bool            { return true }

func publishedOpenAPIDocumentFromHandler(t *testing.T) map[string]any {
	t.Helper()
	response := serveOpenAPIRequest(t, NewAPIHandler(APIRoutes()), http.MethodGet, ApiBasePath+"/openapi.json", "", "read")
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("OpenAPI response = %d %q", response.Code, response.Header().Get("Content-Type"))
	}
	var document map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	return document
}

func newOpenAPITestApp(t *testing.T) *appPkg.App {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)
	t.Setenv("RUSH_GLOBAL_DATA", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(root, "config"))
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	store := config.NewLibraryStore(&config.Config{
		Options:   &config.Options{DataDirectory: root},
		Providers: csync.NewMap[string, config.ProviderConfig](),
	}, root)
	conn, err := db.Connect(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	application, err := appPkg.New(t.Context(), conn, store, appPkg.SkipAgentSetup())
	if err != nil {
		_ = db.Release(root)
		t.Fatal(err)
	}
	t.Cleanup(application.Shutdown)
	return application
}

func serveOpenAPIRequest(t *testing.T, handler http.Handler, method, path, body, scope string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
	}
	r = r.WithContext(apiauth.WithPrincipal(r.Context(), apiauth.Principal{TokenID: "token", Scopes: []string{scope}}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func assertPublishedArrayResponse(t *testing.T, document map[string]any, path, operationID string, expectedKeys []string, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%s response = %d %q", path, response.Code, response.Header().Get("Content-Type"))
	}
	op := openAPIOperation(t, document, path, "get")
	if op["operationId"] != operationID {
		t.Fatalf("%s operation = %v, want %s", path, op["operationId"], operationID)
	}
	responses := op["responses"].(map[string]any)
	content := responses["200"].(map[string]any)["content"].(map[string]any)
	schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
	if schema["type"] != "array" {
		t.Fatalf("%s schema type = %v, want array", path, schema["type"])
	}
	items := schema["items"].(map[string]any)
	if items["type"] != "object" {
		t.Fatalf("%s items schema type = %v, want object", path, items["type"])
	}
	properties := items["properties"].(map[string]any)
	var values []json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &values); err != nil {
		t.Fatal(err)
	}
	if values == nil {
		t.Fatalf("%s returned null, want a JSON array", path)
	}
	wantLength := 1
	if expectedKeys == nil {
		wantLength = 0
	}
	if len(values) != wantLength {
		t.Fatalf("%s array length = %d, want %d", path, len(values), wantLength)
	}
	if len(values) == 0 {
		return
	}
	var item map[string]any
	if err := json.Unmarshal(values[0], &item); err != nil || item == nil {
		t.Fatalf("%s item is not an object: %s (%v)", path, values[0], err)
	}
	if len(item) != len(expectedKeys) {
		t.Fatalf("%s item keys = %v, want %v", path, item, expectedKeys)
	}
	for _, name := range expectedKeys {
		property, ok := properties[name].(map[string]any)
		if !ok || property["type"] != "string" {
			t.Fatalf("%s schema property %q = %#v", path, name, properties[name])
		}
		if _, ok := item[name].(string); !ok {
			t.Fatalf("%s item property %q = %#v, want string", path, name, item[name])
		}
	}
}

func assertPublishedProblemResponse(t *testing.T, document map[string]any, path, operationID string, response *httptest.ResponseRecorder) {
	t.Helper()
	assertPublishedProblemSchema(t, document, path, "post", operationID)
	op := openAPIOperation(t, document, path, "post")
	problem := op["responses"].(map[string]any)["503"].(map[string]any)["content"].(map[string]any)["application/problem+json"].(map[string]any)["schema"].(map[string]any)
	if problem["$ref"] != "#/components/schemas/Problem" {
		t.Fatalf("%s 503 schema = %#v", operationID, problem)
	}
	components := document["components"].(map[string]any)["schemas"].(map[string]any)
	properties := components["Problem"].(map[string]any)["properties"].(map[string]any)
	var value map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	if value == nil || value["status"] != float64(http.StatusServiceUnavailable) {
		t.Fatalf("problem response = %#v", value)
	}
	for name, item := range value {
		property, ok := properties[name].(map[string]any)
		if !ok || !openAPISchemaValueMatches(item, property["type"].(string)) {
			t.Fatalf("problem property %q = %#v violates published schema", name, item)
		}
	}
}

func assertPublishedProblemSchema(t *testing.T, document map[string]any, path, method, operationID string) {
	t.Helper()
	op := openAPIOperation(t, document, path, method)
	if op["operationId"] != operationID {
		t.Fatalf("%s operation = %v, want %s", path, op["operationId"], operationID)
	}
	response, ok := op["responses"].(map[string]any)["503"].(map[string]any)
	if !ok {
		t.Fatalf("%s lacks 503 response", operationID)
	}
	content, ok := response["content"].(map[string]any)["application/problem+json"].(map[string]any)
	if !ok {
		t.Fatalf("%s 503 response content = %#v", operationID, response["content"])
	}
	schema, ok := content["schema"].(map[string]any)
	if !ok || schema["$ref"] != "#/components/schemas/Problem" {
		t.Fatalf("%s 503 response schema = %#v", operationID, content["schema"])
	}
}

func openAPIOperation(t *testing.T, document map[string]any, path, method string) map[string]any {
	t.Helper()
	paths := document["paths"].(map[string]any)
	pathItem, ok := paths[path].(map[string]any)
	if !ok {
		t.Fatalf("published path %q missing", path)
	}
	operation, ok := pathItem[method].(map[string]any)
	if !ok {
		t.Fatalf("published operation %s %q missing", method, path)
	}
	return operation
}

func openAPISchemaValueMatches(value any, kind string) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "integer":
		_, ok := value.(float64)
		return ok
	default:
		return false
	}
}
