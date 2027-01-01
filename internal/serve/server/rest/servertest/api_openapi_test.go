package servertest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

// Breaking change: a generated client without the API server base path targets the wrong REST root.
func TestOpenAPIContractAndDeterminism(t *testing.T) {
	routes := api.APIRoutes()
	first, err := json.Marshal(api.BuildOpenAPIDocument(routes))
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(api.BuildOpenAPIDocument(routes))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatal("OpenAPI output is not deterministic")
	}
	var document map[string]any
	if err := json.Unmarshal(first, &document); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"openapi", "info", "servers", "paths", "components"} {
		if _, ok := document[key]; !ok {
			t.Fatalf("missing %s", key)
		}
	}
	servers := document["servers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["url"] != api.ApiBasePath {
		t.Fatalf("servers=%#v", servers)
	}
	paths := document["paths"].(map[string]any)
	uniquePaths := map[string]bool{}
	for _, route := range routes {
		uniquePaths[route.Pattern] = true
	}
	if len(paths) != len(uniquePaths) {
		t.Fatalf("paths=%d unique route patterns=%d", len(paths), len(uniquePaths))
	}
	for _, route := range routes {
		operation := paths[route.Pattern].(map[string]any)[api.LowercaseASCII(route.Method)].(map[string]any)
		if operation["operationId"] != route.OperationID || operation["x-rush-scope"] != route.Scope {
			t.Fatalf("contract mismatch: %+v", route)
		}
		if api.BodyMethod(route.Method) && route.RequestBodySchema == "" && !route.NoRequestBody {
			t.Errorf("%s lacks body schema", route.OperationID)
		}
		if route.RequestBodySchema != "" {
			body := operation["requestBody"].(map[string]any)
			required, hasRequired := body["required"]
			if route.RequestBodyRequired && (!hasRequired || required != true) {
				t.Errorf("%s required body field=%v, present=%t", route.OperationID, required, hasRequired)
			}
			if !route.RequestBodyRequired && hasRequired {
				t.Errorf("%s optional body unexpectedly declares required=%v", route.OperationID, required)
			}
		}
		responses := operation["responses"].(map[string]any)
		for _, status := range []string{"401", "403", "404", "405", "429", "500"} {
			if _, ok := responses[status]; !ok {
				t.Fatalf("missing response %s", status)
			}
		}
		if route.Pattern == "/health" && !reflect.DeepEqual(operation["security"], []any{}) {
			t.Fatal("health security must be empty")
		}
	}
}

func TestAPIProductionRoutesIntegration(t *testing.T) {
	const plaintextToken = "known-plaintext-token-must-not-be-logged"
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	api := api.NewAPIHandler(api.APIRoutes())
	// Inject the authenticated principal at the same boundary as Chain; the
	// production API handler performs routing and scope authorization.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/health" {
			r = r.WithContext(apiauth.WithPrincipal(r.Context(), apiauth.Principal{Scopes: []string{"read"}}))
		}
		api.ServeHTTP(w, r)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	client := &http.Client{Timeout: 10 * time.Second}
	for _, path := range []string{"/api/v1/health", "/api/v1/version", "/api/v1/openapi.json"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+plaintextToken)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if readErr != nil {
			t.Fatalf("%s body read: %v", path, readErr)
		}
		if closeErr != nil {
			t.Fatalf("%s body close: %v", path, closeErr)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d body=%q", path, response.StatusCode, body)
		}
		if path == "/api/v1/health" && string(body) != "{\"status\":\"ok\"}\n" {
			t.Fatalf("health body=%q", body)
		}
		if path == "/api/v1/version" || path == "/api/v1/openapi.json" {
			var value any
			if err := json.Unmarshal(body, &value); err != nil {
				t.Fatalf("%s response is not JSON: %v", path, err)
			}
		}
	}
	if strings.Contains(logs.String(), plaintextToken) {
		t.Fatal("integration logs contain plaintext token")
	}
}
