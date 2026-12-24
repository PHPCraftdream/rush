package servertest

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// Duplicate of the composer api_read_handlers_test.go fixture: read the moved
// api_read_contract_test.go / api_read_messages_pagination_test.go files need
// it, and the composer original stays (it also serves the attachments tests).
type apiReadFixture struct {
	sessions []session.Session
	messages []message.Message
	models   []api.APIModel
	foreign  string // ID of another checkout's session
}

func (f apiReadFixture) OwnsSession(item session.Session) bool { return item.ID != f.foreign }

func (f apiReadFixture) ListSessions(context.Context) ([]session.Session, error) {
	return append([]session.Session(nil), f.sessions...), nil
}

func (f apiReadFixture) GetSession(_ context.Context, id string) (session.Session, error) {
	for _, item := range f.sessions {
		if item.ID == id {
			return item, nil
		}
	}
	return session.Session{}, sql.ErrNoRows
}

func (f apiReadFixture) ListMessages(context.Context, string) ([]message.Message, error) {
	return append([]message.Message(nil), f.messages...), nil
}

func (f apiReadFixture) ListModels(context.Context) ([]api.APIModel, error) {
	return append([]api.APIModel(nil), f.models...), nil
}

func apiReadRequest(t *testing.T, handler http.Handler, path string, scopes []string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
	r = r.WithContext(apiauth.WithPrincipal(r.Context(), apiauth.Principal{Scopes: scopes}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}
