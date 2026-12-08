package apibatch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCreateBatchHandlerRejectsDuplicateItemsWithHiddenLogic drives the real
// served createBatchHandler (the POST /batches seam at handlers.go), not the
// parser alone: a duplicate `items` structural array whose visible (last)
// array is clean legacy shape but whose earlier array carries P1 logic keys
// must be rejected with 400 before any submit. The map decode walks only the
// last array and Go's struct decoder reuses slice elements across duplicate
// arrays, so without the raw-scan rejection the plain served gate could
// retain hidden logic members. The zero-value service is safe here: the
// handler returns on the parse error before ever reaching s.submit.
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
	require.Contains(t, rec.Body.String(), "request body must be a batch within the trusted depth cap")

	// The visible-last-array placement of the same logic keys is refused by
	// the plain served gate itself (the handler serializes only the fixed detail, never the parser cause; the typed codes are asserted in batchinst) — proving the
	// handler really parses the body at this seam.
	visible := `{"mode":"parallel","items":[{"id":"a","tool":"view","input":{}}]}`
	rec = do(t, visible)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "request body must be a batch within the trusted depth cap")
}
