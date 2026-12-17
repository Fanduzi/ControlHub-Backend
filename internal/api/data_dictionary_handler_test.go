package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type recordingDataDictionaryStub struct {
	listNotesResp   model.SchemaCatalogNoteListResponse
	listNotesErr    error
	upsertNoteResp  model.SchemaCatalogNote
	upsertNoteErr   error
	deleteNoteErr   error
	listFavsResp    model.FavoriteTableListResponse
	listFavsErr     error
	upsertFavResp   model.FavoriteTable
	upsertFavErr    error
	deleteFavErr    error
	erGraphResp     model.ERGraphResponse
	erGraphErr      error
	gotFilter       model.SchemaCatalogNoteFilter
	gotUpsertNote   model.SchemaCatalogNoteUpsertRequest
	gotDeleteNoteID uint64
	gotDeleteFavKey model.FavoriteTableDeleteKey
	gotERTargetID   uint64
	gotERDatabase   string
	gotERSchema     string
	gotERMaxTables  int
}

func (s *recordingDataDictionaryStub) ListNotes(_ context.Context, filter model.SchemaCatalogNoteFilter) (model.SchemaCatalogNoteListResponse, error) {
	s.gotFilter = filter
	return s.listNotesResp, s.listNotesErr
}

func (s *recordingDataDictionaryStub) UpsertNote(_ context.Context, _ service.AuthenticatedUser, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error) {
	s.gotUpsertNote = req
	return s.upsertNoteResp, s.upsertNoteErr
}

func (s *recordingDataDictionaryStub) DeleteNote(_ context.Context, _ service.AuthenticatedUser, noteID uint64) error {
	s.gotDeleteNoteID = noteID
	return s.deleteNoteErr
}

func (s *recordingDataDictionaryStub) ListFavorites(_ context.Context, _ service.AuthenticatedUser) (model.FavoriteTableListResponse, error) {
	return s.listFavsResp, s.listFavsErr
}

func (s *recordingDataDictionaryStub) UpsertFavorite(_ context.Context, _ service.AuthenticatedUser, _ model.FavoriteTableUpsertRequest) (model.FavoriteTable, error) {
	return s.upsertFavResp, s.upsertFavErr
}

func (s *recordingDataDictionaryStub) DeleteFavorite(_ context.Context, _ service.AuthenticatedUser, key model.FavoriteTableDeleteKey) error {
	s.gotDeleteFavKey = key
	return s.deleteFavErr
}

func (s *recordingDataDictionaryStub) GetERGraph(_ context.Context, _ service.AuthenticatedUser, targetID uint64, database, schema string, maxTables int) (model.ERGraphResponse, error) {
	s.gotERTargetID = targetID
	s.gotERDatabase = database
	s.gotERSchema = schema
	s.gotERMaxTables = maxTables
	return s.erGraphResp, s.erGraphErr
}

func newDataDictionaryTestRouter(stub dataDictionaryAPI) http.Handler {
	return NewRouter(Dependencies{
		AuthService:           service.NewAuthService(testAuthUsers, "dd-test-secret"),
		DataDictionaryService: stub,
		QueryExecutionAuth: QueryExecutionAuthConfig{
			Clock: fixedClock(schemaTestNow),
		},
	})
}

func TestDataDictionaryHandlers_StrictJSONAndViewerGuardAndERParams(t *testing.T) {
	stub := &recordingDataDictionaryStub{
		upsertNoteResp: model.SchemaCatalogNote{
			ID:           9,
			ResourceID:   12,
			Database:     "shop_demo",
			Table:        "orders",
			Column:       "status",
			BusinessNote: "0=待支付",
			Tags:         []string{"核心业务"},
			CreatedAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
			UpdatedAt:    time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		},
		erGraphResp: model.ERGraphResponse{
			TargetID: 12,
			Engine:   "mysql",
			Database: "shop_demo",
			Nodes:    []model.ERGraphNode{},
			Edges:    []model.ERGraphEdge{},
		},
	}
	router := newDataDictionaryTestRouter(stub)
	editorTok := mintToken(t, "dd-test-secret", 7, "editor", schemaTestNow)
	viewerTok := mintToken(t, "dd-test-secret", 43, "viewer", schemaTestNow)

	// 1. Unknown JSON field rejected with 400 validation_failed.
	req := httptest.NewRequest(http.MethodPut, "/schema-catalog/notes", strings.NewReader(`{"resourceId":12,"database":"shop_demo","table":"orders","businessNote":"hi","extra":"nope"}`))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("unknown field PUT note = %d %s, want 400 validation_failed", rec.Code, rec.Body.String())
	}

	// 2. Oversized >8 KiB body rejected with 413 payload_too_large.
	huge := `{"resourceId":12,"database":"shop_demo","table":"orders","businessNote":"` + strings.Repeat("a", 9000) + `"}`
	req = httptest.NewRequest(http.MethodPut, "/schema-catalog/notes", strings.NewReader(huge))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT note = %d %s, want 413", rec.Code, rec.Body.String())
	}

	// 3. Viewer gets 403 forbidden on PUT /schema-catalog/notes and DELETE /schema-catalog/notes/{id}.
	req = httptest.NewRequest(http.MethodPut, "/schema-catalog/notes", strings.NewReader(`{"resourceId":12,"database":"shop_demo","table":"orders","businessNote":"hi"}`))
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"forbidden"`) {
		t.Fatalf("viewer PUT note = %d %s, want 403 forbidden", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/schema-catalog/notes/9", nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"forbidden"`) {
		t.Fatalf("viewer DELETE note = %d %s, want 403 forbidden", rec.Code, rec.Body.String())
	}

	// 4. ER graph maxTables validation bounds (0 and 61 rejected, default 36, valid 20 accepted).
	for _, bad := range []string{"/query-targets/12/er-graph?maxTables=0", "/query-targets/12/er-graph?maxTables=61", "/query-targets/12/er-graph?maxTables=abc", "/query-targets/12/er-graph?unknown=1"} {
		req = httptest.NewRequest(http.MethodGet, bad, nil)
		req.Header.Set("Authorization", "Bearer "+viewerTok)
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s = %d %s, want 400", bad, rec.Code, rec.Body.String())
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/query-targets/12/er-graph?database=shop_demo&maxTables=20", nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET valid er-graph = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if stub.gotERTargetID != 12 || stub.gotERDatabase != "shop_demo" || stub.gotERMaxTables != 20 {
		t.Fatalf("unexpected ER graph params: id=%d db=%q max=%d", stub.gotERTargetID, stub.gotERDatabase, stub.gotERMaxTables)
	}

	// 5. Favorite cap exceeded maps to 400 validation_failed.
	stub.upsertFavErr = service.ErrFavoriteTableLimitExceeded
	req = httptest.NewRequest(http.MethodPut, "/me/favorite-tables", strings.NewReader(`{"resourceId":12,"database":"shop_demo","table":"orders"}`))
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("favorite cap error = %d %s, want 400 validation_failed", rec.Code, rec.Body.String())
	}
}
