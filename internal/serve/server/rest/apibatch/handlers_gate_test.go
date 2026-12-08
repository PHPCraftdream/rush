package apibatch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// served createBatchHandler. A duplicate items array with hidden logic is
// refused before submit; visible P1 fields reach the submit seam.
func TestCreateBatchHandlerRejectsDuplicateItemsWithHiddenLogic(t *testing.T) {
	handler := (&APIBatchService{}).createBatchHandler()
	do := func(t *testing.T, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/batches", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	hidden := `{"mode":"parallel","items":[{"id":"a","needs":["b"],"if":"failure()","tool":"view","input":{}}],"items":[{"tool":"view","input":{}}]}`
	rec := do(t, hidden)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "duplicate_field", "the typed parser diagnostic reaches the problem detail")

	// The visible-last-array placement is now accepted by the logic-enabled parser.
	// The zero-value service fails only after parsing/admission reaches submit.
	visible := `{"mode":"parallel","items":[{"id":"a","tool":"view","input":{}}]}`
	rec = do(t, visible)
	require.NotEqual(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Later-lane fields remain closed at this served boundary.
	later := `{"mode":"parallel","items":[{"timeout":"45s","tool":"view","input":{}}]}`
	rec = do(t, later)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "not_yet_available", "a later-lane spelling stays a typed not_yet_available diagnostic")
}
